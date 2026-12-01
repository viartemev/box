package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"box/internal/config"
	"box/internal/machinepolicy"
	"box/internal/policy"
	"box/internal/sandbox"
)

func policyCADir() string   { return filepath.Join(boxHome(), "policy-ca") }
func policyLogPath() string { return filepath.Join(boxHome(), "logs", "policy.log") }

// startPolicy starts the rules proxy when a service of the session has allow
// or deny rules, and points the session at it. finish takes the session's
// result: it stops the proxy and reports the refused requests.
func startPolicy(cfg *config.Config, s *sandbox.Session) (finish func(error), err error) {
	names, err := sandbox.SessionServices(cfg, *s)
	if err != nil {
		return nil, err
	}
	hosts, err := sandbox.PolicyHosts(cfg, names, cfg.Modes[s.Mode].ReadOnly)
	if err != nil || len(hosts) == 0 {
		return func(error) {}, err
	}
	// Without the proxy the rules would silently not apply: fail instead.
	ca, err := policy.LoadCA(policyCADir())
	if err != nil {
		return nil, fmt.Errorf("прокси правил: %w", err)
	}
	if s.Name == "" {
		s.Name = sandbox.SessionName(s.Mode)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("прокси правил: %w", err)
	}
	s.Policy = &sandbox.PolicyProxy{Addr: ln.Addr().String(), CACert: ca.CertFile, Password: randomHex(16)}
	logf, err := openPolicyLog()
	if err != nil {
		ln.Close()
		return nil, fmt.Errorf("прокси правил: %w", err)
	}
	p := policy.New(policy.Options{Hosts: hosts, CA: ca, Password: s.Policy.Password, Log: logf, Session: s.Name})
	go func() { _ = p.Serve(ln) }()
	return func(error) {
		_ = p.Close()
		logf.Close()
		if n := p.Denied(); n > 0 {
			fmt.Fprintf(os.Stderr, "\nbox: правила сервисов (%s) запретили запросов: %d, подробно — %s\n",
				strings.Join(slices.Sorted(maps.Keys(hosts)), ", "), n, policyLogPath())
		}
	}, nil
}

// maxPolicyLogSize is when policy.log is moved to policy.log.1, as dns.log and
// the journal are. The service of bb machines keeps the file open for weeks,
// so the check runs on every write, not once at open.
const maxPolicyLogSize = 8 << 20

// policyLog appends to a log file and rotates it by size. Several processes
// write the same file (every session's proxy and the machines' service): each
// notices when another moved it and opens the new one.
type policyLog struct {
	path string
	max  int64
	mu   sync.Mutex
	f    *os.File
}

// openPolicyLog opens ~/.box/logs/policy.log for appending, readable only by the user.
func openPolicyLog() (*policyLog, error) {
	l := &policyLog{path: policyLogPath(), max: maxPolicyLogSize}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return nil, err
	}
	if err := l.reopen(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *policyLog) reopen() error {
	if l.f != nil {
		l.f.Close()
	}
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	l.f = f
	return err
}

func (l *policyLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return 0, os.ErrClosed
	}
	// Rotation happens under a lock on the file, so two processes do not both
	// move it: the second finds, once it gets the lock, that its file is .1.
	for range 3 {
		if err := syscall.Flock(int(l.f.Fd()), syscall.LOCK_EX); err != nil {
			return 0, err
		}
		have, err1 := l.f.Stat()
		cur, err2 := os.Stat(l.path)
		switch {
		case err1 != nil:
			return 0, err1
		case err2 != nil || !os.SameFile(have, cur):
			// Another process rotated the file (or it was removed): follow the new one.
			if err := l.reopen(); err != nil {
				return 0, err
			}
			continue
		case have.Size() > l.max:
			if err := os.Rename(l.path, l.path+".1"); err != nil {
				return 0, err
			}
			if err := l.reopen(); err != nil {
				return 0, err
			}
			continue
		}
		n, err := l.f.Write(p)
		_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
		return n, err
	}
	return 0, errors.New("policy.log всё время ротируется другим процессом")
}

func (l *policyLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand does not fail on supported systems
	}
	return hex.EncodeToString(b)
}

// machinePolicyHosts are the rules of the services every bb machine gets.
func machinePolicyHosts(cfg *config.Config) (map[string]policy.Host, error) {
	names, err := cfg.MachineServices()
	if err != nil {
		return nil, err
	}
	return sandbox.PolicyHosts(cfg, names, cfg.Modes["machine"].ReadOnly)
}

// machinePolicy brings up the rules proxy of bb machines when a service of
// the machines has rules, and says how a machine reaches it. Unlike a
// session's proxy it is a user service with a fixed port and password: a
// machine outlives this process and is stopped and started again. Once
// started it stays in use without rules too (machinepolicy.Installed): machines
// created with it cannot start without its password.
func machinePolicy(cfg *config.Config) (*sandbox.PolicyProxy, error) {
	hosts, err := machinePolicyHosts(cfg)
	if err != nil || (len(hosts) == 0 && !machinepolicy.Installed()) {
		return nil, err
	}
	// Without the proxy the rules would silently not apply: fail instead.
	ca, err := policy.LoadCA(policyCADir())
	if err != nil {
		return nil, fmt.Errorf("прокси правил машин: %w", err)
	}
	self, err := selfExecutable()
	if err != nil {
		return nil, err
	}
	st, prev, err := machinepolicy.Ensure(self, hosts)
	if err != nil {
		return nil, fmt.Errorf("прокси правил машин: %w", err)
	}
	if prev != nil {
		if w := machineRulesWarning(prev, hosts, runningMachines()); w != "" {
			fmt.Fprintln(os.Stderr, w)
		}
	}
	return &sandbox.PolicyProxy{Addr: st.Addr(), CACert: ca.CertFile, Password: st.Password}, nil
}

// machineRulesWarning names the running machines that a change of the ruled
// hosts breaks: msb trusts the proxy's CA only for the hosts that had rules
// when the machine was created, so such a host fails there (closed, not open)
// until the machine is created anew. A change of the rules of the same hosts
// reaches running machines at once.
func machineRulesWarning(prev, hosts map[string]policy.Host, running []string) string {
	var changed []string
	for h := range hosts {
		if _, ok := prev[h]; !ok {
			changed = append(changed, h)
		}
	}
	for h := range prev {
		if _, ok := hosts[h]; !ok {
			changed = append(changed, h)
		}
	}
	if len(changed) == 0 || len(running) == 0 {
		return ""
	}
	slices.Sort(changed)
	return fmt.Sprintf("box: хосты с правилами у машин поменялись (%s): в уже работающих машинах (%s) они недоступны, пока машину не пересоздать (архив треда в bb)",
		strings.Join(changed, ", "), strings.Join(running, ", "))
}

// runningMachines are the bb machines that are up now.
func runningMachines() []string {
	names, _ := sandbox.Machines()
	var out []string
	for _, n := range names {
		if st, err := sandbox.MachineState(n); err == nil && st == "running" {
			out = append(out, n)
		}
	}
	return out
}

// machinePolicyCheck is box doctor's check of the machines' proxy. started
// is false while no machine has started it.
func machinePolicyCheck(cfg *config.Config) (started bool, err error) {
	hosts, err := machinePolicyHosts(cfg)
	if err != nil {
		return false, err
	}
	return machinepolicy.Check(hosts)
}

// machinePolicyServe is `box __machine-policy-proxy`, the user service that
// machinePolicy starts.
func machinePolicyServe() error {
	ca, err := policy.LoadCA(policyCADir())
	if err != nil {
		return err
	}
	logf, err := openPolicyLog()
	if err != nil {
		return err
	}
	defer logf.Close()
	return machinepolicy.Serve(ca, logf)
}
