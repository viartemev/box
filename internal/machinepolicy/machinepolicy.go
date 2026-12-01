// Package machinepolicy keeps the rules proxy of bb machines (internal/policy)
// running as a user service: a LaunchAgent on macOS, a systemd user unit on
// Linux. A machine outlives the box process that starts it and is stopped and
// started again, while msb fixes the proxy address and password in the
// machine at creation. So the proxy lives on its own, on a port and with a
// password chosen once, and serves every machine with the rules of the
// machines' services.
package machinepolicy

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"box/internal/policy"
)

// Session names the machines in policy.log: one proxy serves them all.
const Session = "box-machine"

func home() string {
	h, _ := os.UserHomeDir()
	return filepath.Join(h, ".box")
}

// Dir holds the proxy's state; the password in it opens the proxy.
func Dir() string             { return filepath.Join(home(), "machine-policy") }
func statePath() string       { return filepath.Join(Dir(), "proxy.json") }
func hostsPath() string       { return filepath.Join(Dir(), "hosts.json") }
func runningPath() string     { return filepath.Join(Dir(), "running") }
func LogPath() string         { return filepath.Join(home(), "logs", "machine-policy-proxy.log") }
func lockPath() string        { return filepath.Join(Dir(), ".lock") }
func listenAddr(p int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(p)) }

// State is how msb reaches the proxy. It is chosen once: running machines
// keep the address and password they were created with.
type State struct {
	Port     int    `json:"port"`
	Password string `json:"password"`
}

// Addr is the proxy's address on the host's loopback.
func (s State) Addr() string { return listenAddr(s.Port) }

// Installed reports whether the proxy was ever started. Machines created
// since then are bound to it: msb asks for its password at every start and
// sends all their traffic through it, so it must keep running even when no
// service has rules any more.
func Installed() bool {
	_, err := os.Stat(statePath())
	return err == nil
}

// start (re)starts the service; tests replace it.
var start = startUnit

// listen opens the proxy's port on the host's loopback, never beyond it.
func listen(st State) (net.Listener, error) { return net.Listen("tcp", st.Addr()) }

// Ensure brings the proxy to hosts, starting or restarting the service when
// needed, and returns how machines reach it. prev are the rules the proxy had
// before a change, nil when nothing changed: machines created before keep
// trusting the proxy's CA only for the hosts that had rules then.
func Ensure(bin string, hosts map[string]policy.Host) (st State, prev map[string]policy.Host, err error) {
	if err := os.MkdirAll(Dir(), 0o700); err != nil {
		return State{}, nil, err
	}
	unlock, err := lock()
	if err != nil {
		return State{}, nil, err
	}
	defer unlock()
	if st, err = loadState(); errors.Is(err, os.ErrNotExist) {
		st, err = newState()
	}
	if err != nil {
		return State{}, nil, err
	}
	data, err := json.Marshal(hosts)
	if err != nil {
		return State{}, nil, err
	}
	unit, err := unitFile(bin, LogPath())
	if err != nil {
		return State{}, nil, err
	}
	haveUnit, _ := os.ReadFile(unitPath())
	if string(haveUnit) == unit && runningVersion() == version(data) && Alive(st) {
		return st, nil, nil
	}
	if have, err := os.ReadFile(hostsPath()); err == nil && string(have) != string(data) {
		_ = json.Unmarshal(have, &prev)
		if prev == nil {
			prev = map[string]policy.Host{}
		}
	}
	for _, d := range []string{filepath.Dir(LogPath()), filepath.Dir(unitPath())} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return State{}, nil, err
		}
	}
	if err := writeFile(hostsPath(), data); err != nil {
		return State{}, nil, err
	}
	if err := os.WriteFile(unitPath(), []byte(unit), 0o644); err != nil {
		return State{}, nil, err
	}
	if err := start(); err != nil {
		return State{}, nil, err
	}
	if err := waitRunning(st, version(data), 40, 250*time.Millisecond); err != nil {
		return State{}, nil, err
	}
	return st, prev, nil
}

// Check reports whether the proxy is up with hosts. A proxy that was never
// started is not an error: the first machine starts it.
func Check(hosts map[string]policy.Host) (started bool, err error) {
	st, err := loadState()
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if !Alive(st) {
		return true, fmt.Errorf("прокси правил машин (%s) не отвечает: лог %s, служба %s", st.Addr(), LogPath(), ServiceName)
	}
	data, err := json.Marshal(hosts)
	if err != nil {
		return true, err
	}
	if runningVersion() != version(data) {
		return true, errors.New("прокси правил машин работает со старыми правилами: обновятся при следующем запуске машины")
	}
	return true, nil
}

// Serve is the service itself: it serves the rules from hosts.json on the
// fixed port until the listener fails.
func Serve(ca *policy.CA, log io.Writer) error {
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
		return fmt.Errorf("%s: %w", hostsPath(), err)
	}
	ln, err := listen(st)
	if err != nil {
		return err
	}
	p := policy.New(policy.Options{Hosts: hosts, CA: ca, Password: st.Password, Log: log, Session: Session})
	// Ensure waits for this: the port is open and these are the rules served.
	if err := writeFile(runningPath(), []byte(version(data))); err != nil {
		ln.Close()
		return err
	}
	return p.Serve(ln)
}

// Alive reports whether the box proxy answers on the port: without the
// password it asks for one.
func Alive(st State) bool {
	c, err := net.DialTimeout("tcp", st.Addr(), time.Second)
	if err != nil {
		return false
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(c, "CONNECT box-probe:443 HTTP/1.1\r\nHost: box-probe:443\r\n\r\n"); err != nil {
		return false
	}
	line, _ := bufio.NewReader(c).ReadString('\n')
	return strings.HasPrefix(line, "HTTP/1.1 407 ")
}

func waitRunning(st State, want string, attempts int, pause time.Duration) error {
	for i := range attempts {
		if runningVersion() == want && Alive(st) {
			return nil
		}
		if i < attempts-1 {
			time.Sleep(pause)
		}
	}
	return fmt.Errorf("прокси правил машин (%s) не запустился (лог: %s)", st.Addr(), LogPath())
}

func runningVersion() string {
	data, _ := os.ReadFile(runningPath())
	return strings.TrimSpace(string(data))
}

func version(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

func loadState() (State, error) {
	data, err := os.ReadFile(statePath())
	if err != nil {
		return State{}, err
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return State{}, fmt.Errorf("%s: %w", statePath(), err)
	}
	if st.Port <= 0 || st.Port > 65535 || st.Password == "" {
		return State{}, fmt.Errorf("%s: нет порта или пароля", statePath())
	}
	return st, nil
}

// The proxy's port is fixed for the machines' lifetime, so it must not come
// from the ephemeral range (49152-65535 on macOS, 32768-60999 on Linux): after
// a reboot any outgoing connection may hold it while the service starts.
const (
	portMin = 18000
	portMax = 29999
)

// newState picks a free port below the ephemeral range and a password and
// saves them.
func newState() (State, error) {
	port, err := freePort()
	if err != nil {
		return State{}, err
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return State{}, err
	}
	st := State{Port: port, Password: hex.EncodeToString(b)}
	data, err := json.Marshal(st)
	if err != nil {
		return State{}, err
	}
	return st, writeFile(statePath(), data)
}

// freePort tries random ports in [portMin, portMax] until one accepts a listener.
func freePort() (int, error) {
	for range 50 {
		n, err := rand.Int(rand.Reader, big.NewInt(portMax-portMin+1))
		if err != nil {
			return 0, err
		}
		port := portMin + int(n.Int64())
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			continue
		}
		ln.Close()
		return port, nil
	}
	return 0, fmt.Errorf("нет свободного порта в %d-%d для прокси правил машин", portMin, portMax)
}

func lock() (func(), error) {
	f, err := os.OpenFile(lockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// writeFile replaces path in one step, readable only by the user.
func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
