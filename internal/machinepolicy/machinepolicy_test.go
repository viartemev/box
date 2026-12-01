package machinepolicy

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"box/internal/policy"
)

var gitlab = map[string]policy.Host{
	"gitlab.example.corp": {Service: "gitlab", Deny: mustRules("POST /api/v4/personal_access_tokens*")},
}

func mustRules(rules ...string) []policy.Rule {
	r, err := policy.ParseRules(rules)
	if err != nil {
		panic(err)
	}
	return r
}

// fakeService stands in for launchd: each start serves the current files in
// this process, as `box __machine-policy-proxy` would.
type fakeService struct {
	ca     *policy.CA
	starts int
	mu     sync.Mutex
	stop   func()
}

func (f *fakeService) start() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	if f.stop != nil {
		f.stop()
	}
	st, err := loadState()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(hostsPath())
	if err != nil {
		return err
	}
	var hosts map[string]policy.Host
	if err := json.Unmarshal(data, &hosts); err != nil {
		return err
	}
	p := policy.New(policy.Options{Hosts: hosts, CA: f.ca, Password: st.Password, Log: io.Discard, Session: Session})
	ln, err := listen(st)
	if err != nil {
		return err
	}
	if err := writeFile(runningPath(), []byte(version(data))); err != nil {
		return err
	}
	go func() { _ = p.Serve(ln) }()
	f.stop = func() { _ = p.Close() }
	return nil
}

func setup(t *testing.T) *fakeService {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	ca, err := policy.LoadCA(filepath.Join(t.TempDir(), "ca"))
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeService{ca: ca}
	old := start
	start = f.start
	t.Cleanup(func() {
		start = old
		if f.stop != nil {
			f.stop()
		}
	})
	return f
}

// The port and password are chosen once: machines keep what they were created with.
func TestEnsureKeepsStateAndRestartsOnlyOnChange(t *testing.T) {
	f := setup(t)
	if started, err := Check(gitlab); started || err != nil || Installed() {
		t.Errorf("до первой машины: started=%v err=%v", started, err)
	}
	st, prev, err := Ensure("/opt/box", gitlab)
	if err != nil {
		t.Fatal(err)
	}
	if prev != nil || f.starts != 1 || !Alive(st) || !Installed() {
		t.Fatalf("первый запуск: prev=%v starts=%d alive=%v", prev, f.starts, Alive(st))
	}
	if fi, err := os.Stat(statePath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("файл с паролем: %v %v", fi.Mode(), err)
	}
	if fi, err := os.Stat(Dir()); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("папка прокси: %v %v", fi.Mode(), err)
	}
	if started, err := Check(gitlab); !started || err != nil {
		t.Errorf("после запуска: started=%v err=%v", started, err)
	}

	again, prev, err := Ensure("/opt/box", gitlab)
	if err != nil || again != st || prev != nil || f.starts != 1 {
		t.Errorf("те же правила: state=%v prev=%v starts=%d err=%v", again, prev, f.starts, err)
	}

	more := map[string]policy.Host{"registry.npmjs.org": {Service: "npm", Allow: mustRules("GET *")}}
	for h, r := range gitlab {
		more[h] = r
	}
	if started, err := Check(more); !started || err == nil {
		t.Errorf("новые правила ещё не применены: started=%v err=%v", started, err)
	}
	again, prev, err = Ensure("/opt/box", more)
	if err != nil || again != st || f.starts != 2 {
		t.Fatalf("новые правила: state=%v starts=%d err=%v", again, f.starts, err)
	}
	if _, ok := prev["gitlab.example.corp"]; !ok || len(prev) != 1 {
		t.Errorf("прежние правила: %v", prev)
	}

	// A proxy that died is brought back even with the same rules.
	f.stop()
	f.stop = nil
	if started, err := Check(more); !started || err == nil || !strings.Contains(err.Error(), "не отвечает") {
		t.Errorf("прокси упал: started=%v err=%v", started, err)
	}
	if _, prev, err := Ensure("/opt/box", more); err != nil || prev != nil || f.starts != 3 {
		t.Errorf("перезапуск: prev=%v starts=%d err=%v", prev, f.starts, err)
	}

	// A new box binary path is a new unit file: the service restarts with it.
	if _, _, err := Ensure("/usr/local/bin/box", more); err != nil || f.starts != 4 {
		t.Errorf("новый путь box: starts=%d err=%v", f.starts, err)
	}
	unit, _ := os.ReadFile(unitPath())
	if !bytes.Contains(unit, []byte("/usr/local/bin/box")) || !bytes.Contains(unit, []byte("__machine-policy-proxy")) {
		t.Errorf("unit:\n%s", unit)
	}
}

// Something else on the port is not the proxy.
func TestAliveWantsTheProxy(t *testing.T) {
	ln, err := listen(State{Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
			c.Close()
		}
	}()
	st := State{Port: ln.Addr().(*net.TCPAddr).Port}
	if Alive(st) {
		t.Error("чужой сервер принят за прокси")
	}
}

func TestNewStatePortOutsideEphemeralRange(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		st, err := newState()
		if err != nil {
			t.Fatal(err)
		}
		if st.Port < portMin || st.Port > portMax {
			t.Fatalf("порт %d вне %d-%d", st.Port, portMin, portMax)
		}
	}
}
