package dns

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"box/internal/config"
)

// The built-in config has no corporate zone: the Corefile has no corp block
// and no empty forward that CoreDNS would refuse to start with.
func TestCorefileWithoutCorp(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // ignore the developer's own box.yaml
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cf, err := Corefile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(cf, "allow corp") || strings.Contains(cf, "forward .  {") || strings.Contains(cf, "forward . {") {
		t.Errorf("блок corp без корпоративных сервисов:\n%s", cf)
	}
	if !strings.Contains(cf, "api.anthropic.com:5353") || !strings.Contains(cf, ".:5353 {") {
		t.Errorf("нет публичного блока или NXDOMAIN:\n%s", cf)
	}
}

func TestCorefile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home) // ignore the developer's own box.yaml
	profile := "dns:\n  corp: [10.0.0.53]\nservices:\n  git: {host: git.example.corp, dns: corp}\n"
	os.MkdirAll(filepath.Dir(config.ProfilePath()), 0o755)
	if err := os.WriteFile(config.ProfilePath(), []byte(profile), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cf, err := Corefile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"git.example.corp:5353",
		"forward . 10.0.0.53 {",
		"policy sequential",
		"api.anthropic.com:5353",
		"auth.docker.io:5353", // also of dockerhub
		"files.pythonhosted.org:5353",
		"forward . " + cfg.DNS.Public.String() + " {",
		".:5353 {",
		"rcode NXDOMAIN",
		"config.box.invalid:5353 {",
		"reload 2s 0s",
	} {
		if !strings.Contains(cf, want) {
			t.Errorf("в Corefile нет %q", want)
		}
	}
	// Echo services hand back whatever the agent sends, including substituted tokens.
	for _, echo := range []string{"httpbin", "postman-echo", "pastebin", "webhook.site"} {
		if strings.Contains(cf, echo) {
			t.Errorf("эхо-сервис %s в allowlist DNS", echo)
		}
	}
}

// Lines are copied from a real dns.log (LaunchAgent on a Mac behind a system VPN).
func TestDiagnose(t *testing.T) {
	for name, tc := range map[string]struct{ log, want string }{
		"LAN broken pipe": {
			"[INFO] allow public A api.anthropic.com. SERVFAIL\n[ERROR] plugin/errors: 2 api.anthropic.com. A: write udp 192.168.10.180:54121->192.168.10.1:53: write: broken pipe\n",
			"«Локальной сети»",
		},
		"VPN fake-ip timeout": {
			"[ERROR] plugin/errors: 2 api.anthropic.com. AAAA: read udp 198.18.0.1:61210->1.1.1.1:53: i/o timeout\n",
			"VPN",
		},
		"plain timeout": {
			"[ERROR] plugin/errors: 2 x. A: read udp 10.1.2.3:5000->9.9.9.9:53: i/o timeout\n",
			"9.9.9.9 не отвечает",
		},
		"newest wins": {
			"[ERROR] plugin/errors: 2 x. A: write udp 192.168.10.180:1->192.168.10.1:53: write: broken pipe\n[ERROR] plugin/errors: 2 x. A: read udp 198.18.0.1:2->8.8.8.8:53: i/o timeout\n",
			"VPN",
		},
	} {
		if got := Diagnose(tc.log); !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q не содержит %q", name, got, tc.want)
		}
	}
	for _, quiet := range []string{"", "[INFO] allow public A api.anthropic.com. NOERROR\n"} {
		if got := Diagnose(quiet); got != "" {
			t.Errorf("без ошибок подсказка должна быть пустой, а не %q", got)
		}
	}
}

// The version answers through the resolver itself and must change with the list.
func TestCorefileVersion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	cf, v1, err := render(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(v1) != 16 || !strings.Contains(cf, "answer \"config.box.invalid. 0 IN TXT "+v1+"\"") {
		t.Errorf("версия %q не отдаётся служебным именем:\n%s", v1, cf)
	}
	if _, again, _ := render(cfg); again != v1 {
		t.Errorf("версия не стабильна: %s, потом %s", v1, again)
	}
	cfg.Services["box-test"] = config.Service{Host: "new.example.org"}
	if _, v2, _ := render(cfg); v2 == v1 {
		t.Error("новый сервис не меняет версию Corefile")
	}
	// The version name is box's own: it is not an allowed host and never goes upstream.
	corp, public := cfg.DNSNames()
	for _, n := range append(corp, public...) {
		if strings.HasSuffix(n, ".invalid") {
			t.Errorf("служебное имя %s в allowlist", n)
		}
	}
}

func TestDeadResolverIsNotAlive(t *testing.T) {
	// A port nothing listens on.
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := pc.LocalAddr().String()
	pc.Close()
	if _, ok := runningVersion(addr); ok {
		t.Error("резолвер, который не отвечает, считается живым")
	}
}

func TestWaitApplied(t *testing.T) {
	for name, tc := range map[string]struct {
		versions []string // what the resolver answers on each poll; the last one repeats
		failure  string
		want     error
	}{
		"already":         {[]string{"new"}, "", nil},
		"after a reload":  {[]string{"old", "old", "new"}, "", nil},
		"refused":         {[]string{"old"}, "Unknown directive 'x'", errRefused},
		"applied wins":    {[]string{"new"}, "stale failure", nil},
		"never picked up": {[]string{"old"}, "", errNotApplied},
		"not answering":   {[]string{""}, "", errNotApplied},
	} {
		polls := 0
		running := func() string {
			v := tc.versions[min(polls, len(tc.versions)-1)]
			polls++
			return v
		}
		err := waitApplied("new", running, func() string { return tc.failure }, 20*time.Millisecond, time.Millisecond)
		if !errors.Is(err, tc.want) || (tc.want == nil && err != nil) {
			t.Errorf("%s: %v, ожидалось %v", name, err, tc.want)
		}
		if tc.failure != "" && err != nil && !strings.Contains(err.Error(), tc.failure) {
			t.Errorf("%s: в ошибке нет причины: %v", name, err)
		}
	}
}

// Lines are copied from a CoreDNS 1.15.0 log.
func TestReloadFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dns.log")
	old := "[ERROR] plugin/reload: Corefile changed but reload failed: starting with listener file descriptors: Corefile:6 - Error during parsing: Unknown directive 'old'\n"
	os.WriteFile(path, []byte(old+"[INFO] Reloading\n[INFO] Reloading complete\n"), 0o644)
	from := int64(len(old))
	if got := reloadFailure(path, from); got != "" {
		t.Errorf("ошибка до записи Corefile не должна учитываться: %q", got)
	}
	for _, line := range []string{
		"[WARNING] plugin/reload: Corefile parse failed: Corefile:24 - Syntax error: Unexpected token 'x', expecting '}'\n",
		"[ERROR] plugin/reload: Corefile changed but reload failed: starting with listener file descriptors: Corefile:6 - Error during parsing: Unknown directive 'nosuchplugin'\n",
	} {
		os.WriteFile(path, []byte(old+line), 0o644)
		if got := reloadFailure(path, from); got == "" || !strings.Contains(line, got) {
			t.Errorf("не найдена причина в %q: %q", line, got)
		}
	}
	if got := reloadFailure(path, 1<<20); got == "" {
		t.Error("после ротации лога ошибка должна искаться с начала")
	}
}

// fakeResolver stands in for CoreDNS: it answers with the version of the
// Corefile it last accepted, and picks up the file on disk when asked.
type fakeResolver struct {
	alive    bool
	version  string // running version; "" is a config without the version name
	accept   bool   // take a changed file on the next poll
	refuse   string // log this cause instead of taking the file
	installs int
}

func setupEnsure(t *testing.T) (*config.Config, *fakeResolver) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Dir(corefile()), 0o755)
	os.MkdirAll(filepath.Dir(logPath()), 0o755)
	f := &fakeResolver{alive: true}
	oldRunning, oldInstall, oldTimeout := runningVersion, install, reloadTimeout
	t.Cleanup(func() { runningVersion, install, reloadTimeout = oldRunning, oldInstall, oldTimeout })
	reloadTimeout = 50 * time.Millisecond
	runningVersion = func(string) (string, bool) {
		if cf, err := os.ReadFile(corefile()); err == nil && f.alive {
			m := regexp.MustCompile(`IN TXT ([0-9a-f]+)`).FindSubmatch(cf)
			switch {
			case m != nil && string(m[1]) != f.version && f.refuse != "":
				lf, _ := os.OpenFile(logPath(), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
				fmt.Fprintf(lf, "[ERROR] plugin/reload: Corefile changed but reload failed: %s\n", f.refuse)
				lf.Close()
				f.refuse = ""
			case m != nil && f.accept:
				f.version = string(m[1])
			}
		}
		return f.version, f.alive
	}
	install = func(cfg *config.Config) error {
		f.installs++
		cf, v, _ := render(cfg)
		f.alive, f.version = true, v
		return os.WriteFile(corefile(), []byte(cf), 0o644)
	}
	return cfg, f
}

func TestEnsureCurrentReloadsWithoutRestart(t *testing.T) {
	cfg, f := setupEnsure(t)
	oldCF, oldV, _ := render(cfg)
	os.WriteFile(corefile(), []byte(oldCF), 0o644)
	f.version, f.accept = oldV, true

	if err := EnsureCurrent(cfg); err != nil || f.installs != 0 {
		t.Fatalf("актуальный резолвер: err=%v, перезапусков %d", err, f.installs)
	}
	cfg.Services["box-test"] = config.Service{Host: "new.example.org"}
	newCF, newV, _ := render(cfg)
	if err := EnsureCurrent(cfg); err != nil {
		t.Fatal(err)
	}
	if f.installs != 0 {
		t.Errorf("смена списка перезапустила резолвер (%d раз)", f.installs)
	}
	if got, _ := os.ReadFile(corefile()); string(got) != newCF || f.version != newV {
		t.Error("новый Corefile не записан или не применён")
	}
}

func TestEnsureCurrentRefusedKeepsOldConfig(t *testing.T) {
	cfg, f := setupEnsure(t)
	oldCF, oldV, _ := render(cfg)
	os.WriteFile(corefile(), []byte(oldCF), 0o644)
	f.version, f.refuse = oldV, "Unknown directive 'nosuchplugin'"

	cfg.Services["box-test"] = config.Service{Host: "new.example.org"}
	err := EnsureCurrent(cfg)
	if !errors.Is(err, errRefused) || !strings.Contains(err.Error(), "nosuchplugin") {
		t.Errorf("отказ резолвера не замечен: %v", err)
	}
	if f.installs != 0 {
		t.Error("после отказа резолвер перезапущен со сломанным Corefile")
	}
	if got, _ := os.ReadFile(corefile()); string(got) != oldCF {
		t.Error("на диске должен остаться Corefile, с которым резолвер работает")
	}
}

func TestEnsureCurrentRestarts(t *testing.T) {
	for name, prep := range map[string]func(f *fakeResolver){
		"not answering":      func(f *fakeResolver) { f.alive = false },
		"before reload":      func(f *fakeResolver) { f.version = "" },
		"reload not applied": func(f *fakeResolver) { f.version = "0000000000000000" },
		"log full": func(f *fakeResolver) {
			os.WriteFile(logPath(), nil, 0o644)
			os.Truncate(logPath(), maxLogSize+1)
		},
	} {
		cfg, f := setupEnsure(t)
		cf, v, _ := render(cfg)
		os.WriteFile(corefile(), []byte(cf), 0o644)
		f.version = v
		prep(f)
		if err := EnsureCurrent(cfg); err != nil || f.installs != 1 {
			t.Errorf("%s: err=%v, перезапусков %d, ожидался 1", name, err, f.installs)
		}
	}
}

// Two box processes starting at once must not both restart the resolver: the
// second waits for the first and finds it up. Here two goroutines, each with
// its own lock file descriptor, as two processes would have.
func TestEnsureCurrentOneRestartAtATime(t *testing.T) {
	cfg, f := setupEnsure(t)
	f.alive = false
	var mu sync.Mutex // the fake's own state; the lock under test is a file lock
	running, inner := runningVersion, install
	runningVersion = func(l string) (string, bool) {
		mu.Lock()
		defer mu.Unlock()
		return running(l)
	}
	install = func(c *config.Config) error {
		time.Sleep(100 * time.Millisecond) // launchctl takes its time
		mu.Lock()
		defer mu.Unlock()
		return inner(c)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = EnsureCurrent(cfg)
		}()
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatal(errs)
	}
	mu.Lock()
	defer mu.Unlock()
	if f.installs != 1 {
		t.Errorf("перезапусков %d, ожидался 1", f.installs)
	}
}

func TestLogRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dns.log")
	os.WriteFile(path, []byte("small\n"), 0o644)
	rotateLog(path)
	if _, err := os.Stat(path + ".1"); err == nil {
		t.Error("маленький лог не должен ротироваться")
	}
	os.Truncate(path, maxLogSize+1)
	rotateLog(path)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("полный лог должен быть убран")
	}
	if fi, err := os.Stat(path + ".1"); err != nil || fi.Size() != maxLogSize+1 {
		t.Errorf("прежний лог не сохранён: %v", err)
	}
}

// An also host goes to the upstream of its service: an internal CDN of a corp
// service would not resolve through the public DNS.
func TestCorefileAlsoHostsFollowService(t *testing.T) {
	withProfile(t, "dns: {corp: 10.0.0.53}\nservices:\n  jira: {host: jira.example.corp, description: Jira, dns: corp, secret: jira, env: JIRA_TOKEN, headers: [Authorization], modes: [box]}\n")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	jira := cfg.Services["jira"]
	jira.Also = []string{"static.wiki.example.corp"}
	cfg.Services["jira"] = jira
	cf, err := Corefile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, block := range strings.Split(cf, "\n\n") {
		switch {
		case strings.Contains(block, "static.wiki.example.corp:5353"):
			if !strings.Contains(block, "forward . "+cfg.DNS.Corp.String()+" {") {
				t.Errorf("also corp-сервиса не в corp-блоке:\n%s", block)
			}
		case strings.Contains(block, "auth.docker.io:5353"):
			if !strings.Contains(block, "forward . "+cfg.DNS.Public.String()+" {") {
				t.Errorf("also public-сервиса не в public-блоке:\n%s", block)
			}
		}
	}
	if !strings.Contains(cf, "static.wiki.example.corp:5353") || !strings.Contains(cf, "auth.docker.io:5353") {
		t.Errorf("нет also-хостов в Corefile:\n%s", cf)
	}
}

// fakeDNSResolver answers on UDP like the box resolver whose corporate upstream is
// unreachable: SERVFAIL for the given name, NXDOMAIN for everything else.
func fakeDNSResolver(t *testing.T, pc net.PacketConn, servfail string) {
	t.Helper()
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if n < 12 {
				continue
			}
			// The question: labels up to the zero byte, then type and class.
			i, labels := 12, []string{}
			for i < n && buf[i] != 0 {
				l := int(buf[i])
				if i+1+l > n {
					break
				}
				labels = append(labels, string(buf[i+1:i+1+l]))
				i += 1 + l
			}
			end := i + 5
			if end > n {
				continue
			}
			rcode := byte(3) // NXDOMAIN
			if strings.Join(labels, ".") == servfail {
				rcode = 2
			}
			resp := append([]byte{buf[0], buf[1], 0x81, 0x80 | rcode, 0, 1, 0, 0, 0, 0, 0, 0}, buf[12:end]...)
			pc.WriteTo(resp, addr)
		}
	}()
}

func TestInstallWaitsForProcessNotUpstreams(t *testing.T) {
	withProfile(t, "dns: {corp: 10.0.0.53}\nservices:\n  git: {host: git.example.corp, dns: corp}\n")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	corp, _ := cfg.DNSNames()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fakeDNSResolver(t, pc, corp[0])
	cfg.DNS.Listen = pc.LocalAddr().String()
	// Without VPN: the resolver is up, the corporate name does not resolve.
	if err := waitAlive(cfg.DNS.Listen, 3, 10*time.Millisecond); err != nil {
		t.Errorf("живой резолвер не дождались: %v", err)
	}
	if err := Check(cfg); err == nil || !strings.Contains(err.Error(), "VPN") {
		t.Errorf("Check без корпоративного DNS: %v", err)
	}
}

func TestWaitAliveWaitsForLateStart(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := pc.LocalAddr().String()
	pc.Close()
	if err := waitAlive(addr, 2, 10*time.Millisecond); err == nil {
		t.Error("резолвер, который не отвечает, дождались")
	}
	// launchd returns before CoreDNS listens.
	go func() {
		time.Sleep(150 * time.Millisecond)
		if pc, err := net.ListenPacket("udp", addr); err == nil {
			fakeDNSResolver(t, pc, "")
		}
	}()
	if err := waitAlive(addr, 40, 50*time.Millisecond); err != nil {
		t.Error(err)
	}
}

// withProfile writes a company profile for the test: the built-in config has no corp services.
func withProfile(t *testing.T, profile string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	os.MkdirAll(filepath.Dir(config.ProfilePath()), 0o755)
	if err := os.WriteFile(config.ProfilePath(), []byte(profile), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWaitAliveAndCheckPublicIncludeDiagnose(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := os.MkdirAll(filepath.Dir(LogPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	logLine := "[ERROR] plugin/errors: 2 api.anthropic.com. A: write udp 192.168.1.10:55555->192.168.1.1:53: write: broken pipe\n"
	if err := os.WriteFile(LogPath(), []byte(logLine), 0o644); err != nil {
		t.Fatal(err)
	}
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := pc.LocalAddr().String()
	pc.Close()

	if err := waitAlive(addr, 1, time.Millisecond); err == nil || !strings.Contains(err.Error(), "LaunchAgent") {
		t.Errorf("waitAlive должен включать подсказку Diagnose, получено: %v", err)
	}

	cfg, err := config.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	cfg.DNS.Listen = addr
	if err := CheckPublic(cfg); err == nil || !strings.Contains(err.Error(), "LaunchAgent") {
		t.Errorf("CheckPublic должен включать подсказку Diagnose, получено: %v", err)
	}
}
