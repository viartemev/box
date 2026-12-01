// Package dns runs the split resolver for sandboxes: CoreDNS as a user service
// (a LaunchAgent on macOS, a systemd user unit on Linux), with a Corefile
// generated from the same services as the sandbox allowlist.
package dns

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"text/template"
	"time"

	"box/internal/config"
)

// Home is box's data directory: binaries, generated files, logs. BOX_HOME moves
// it: a Homebrew install keeps its state under the prefix (see
// packaging/homebrew/box.rb), an install.sh one keeps it in ~/.box.
func Home() string {
	if dir := os.Getenv("BOX_HOME"); dir != "" {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".box")
}

// coreDNSBin is the CoreDNS binary: the one install.sh put into box's home, or,
// for a package install, the one that came with box. A keg path changes with
// every version, so a Homebrew keg is reached through opt/box — a stable name
// the resolver's LaunchAgent can keep across upgrades.
func coreDNSBin() string {
	if p := filepath.Join(Home(), "bin", "coredns"); fileExists(p) {
		return p
	}
	if p := kegCoreDNS(); p != "" {
		return p
	}
	return filepath.Join(Home(), "bin", "coredns")
}

// kegCoreDNS is CoreDNS next to the box binary inside a Homebrew keg, by the
// stable opt path: <prefix>/Cellar/box/<version>/libexec → <prefix>/opt/box/libexec.
func kegCoreDNS() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return kegCoreDNSFrom(exe)
}

// kegCoreDNSFrom is kegCoreDNS for a given executable path.
func kegCoreDNSFrom(exe string) string {
	dir := filepath.Dir(exe)
	if !fileExists(filepath.Join(dir, "coredns")) {
		return ""
	}
	// …/Cellar/box/0.1.5/libexec/box-bin → …/opt/box/libexec/coredns
	if i := strings.Index(dir, "/Cellar/box/"); i >= 0 {
		return filepath.Join(dir[:i], "opt", "box", "libexec", "coredns")
	}
	return filepath.Join(dir, "coredns")
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func corefile() string { return filepath.Join(Home(), "dns", "Corefile") }

var corefileTmpl = template.Must(template.New("Corefile").Parse(`# Сгенерировано box из box.yaml — не править руками.
# Внутренние имена → корпоративный DNS, разрешённые публичные → внешний, остальное → NXDOMAIN.
# CoreDNS сам перечитывает этот файл (reload). {{.VersionName}} отвечает версией файла:
# по ней box видит, что резолвер работает с новой конфигурацией.
{{- if .Corp}}

{{range .Corp}}{{.}}:{{$.Port}} {{end}}{
	bind {{.Bind}}
	forward . {{.CorpDNS}} {
		policy sequential
		health_check 5s
	}
	log . "allow corp {type} {name} {rcode}"
	errors
}
{{- end}}
{{- if .Public}}

{{range .Public}}{{.}}:{{$.Port}} {{end}}{
	bind {{.Bind}}
	forward . {{.PublicDNS}} {
		policy sequential
		health_check 5s
	}
	log . "allow public {type} {name} {rcode}"
	errors
}
{{- end}}

{{.VersionName}}:{{.Port}} {
	bind {{.Bind}}
	reload {{.ReloadEvery}} 0s
	template IN TXT {
		answer "{{.VersionName}}. 0 IN TXT {{.Version}}"
	}
	template ANY ANY {
		rcode NXDOMAIN
	}
}

.:{{.Port}} {
	bind {{.Bind}}
	template ANY ANY {
		rcode NXDOMAIN
	}
	log . "deny {type} {name}"
}
`))

// versionName answers with the version of the Corefile the resolver runs, so
// box can tell when a rewritten file has been picked up. .invalid is reserved
// (RFC 6761): no real host lives there and the name never goes upstream. A VM
// can query it too, which is harmless: the answer is a hash of a file made of
// the allowed names, it is served locally, and the name is not in the network
// allowlist. The block has no log: box asks it before every session.
const versionName = "config.box.invalid"

// reloadEvery is how often CoreDNS rereads the Corefile: the minimum of the
// reload plugin. There is one resolver, so no jitter.
const reloadEvery = 2 * time.Second

// reloadTimeout is how long a reload may take before box falls back to a restart.
var reloadTimeout = 5 * reloadEvery

// Corefile renders the resolver config for cfg.
func Corefile(cfg *config.Config) (string, error) {
	cf, _, err := render(cfg)
	return cf, err
}

// render returns the Corefile and its version: a hash of the file rendered
// without the version, so any change to the names, upstreams or the template
// itself gives a new one.
func render(cfg *config.Config) (cf, version string, err error) {
	bind, port, err := net.SplitHostPort(cfg.DNS.Listen)
	if err != nil {
		return "", "", fmt.Errorf("dns.listen: %w", err)
	}
	corp, public := cfg.DNSNames()
	data := map[string]any{
		"Bind": bind, "Port": port, "Corp": corp, "Public": public,
		"CorpDNS": cfg.DNS.Corp.String(), "PublicDNS": cfg.DNS.Public.String(),
		"VersionName": versionName, "ReloadEvery": reloadEvery, "Version": "",
	}
	var b bytes.Buffer
	if err := corefileTmpl.Execute(&b, data); err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(b.Bytes())
	data["Version"] = hex.EncodeToString(sum[:8])
	b.Reset()
	err = corefileTmpl.Execute(&b, data)
	return b.String(), data["Version"].(string), err
}

// lock serializes box processes over the shared resolver until the returned
// function is called (or the process exits). Two sessions starting at once
// would otherwise both rotate the log, rewrite the Corefile and restart the
// service, one under the other's feet.
func lock() (func(), error) {
	dir := filepath.Dir(corefile())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// Install writes the Corefile and the service file and (re)starts the resolver.
func Install(cfg *config.Config) error {
	unlock, err := lock()
	if err != nil {
		return err
	}
	defer unlock()
	return installLocked(cfg)
}

// installLocked is Install for a caller that holds the lock.
func installLocked(cfg *config.Config) error {
	if _, err := os.Stat(coreDNSBin()); err != nil {
		return fmt.Errorf("нет %s: запустите install.sh", coreDNSBin())
	}
	cf, err := Corefile(cfg)
	if err != nil {
		return err
	}
	logPath := logPath()
	for _, d := range []string{filepath.Dir(corefile()), filepath.Dir(logPath), filepath.Dir(unitPath())} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	rotateLog(logPath)
	if err := writeFile(corefile(), []byte(cf)); err != nil {
		return err
	}
	unit, err := unitFile(coreDNSBin(), corefile(), logPath)
	if err != nil {
		return err
	}
	if err := os.WriteFile(unitPath(), []byte(unit), 0o644); err != nil {
		return err
	}
	if err := startUnit(); err != nil {
		return err
	}
	// The service manager returns before CoreDNS listens; wait for it. Only for the process:
	// the upstreams are Check's business (box doctor). Without VPN the corporate
	// DNS does not answer, and waiting for it here would fail every session —
	// box ask included — although the resolver is up and public names resolve.
	return waitAlive(cfg.DNS.Listen, 20, 250*time.Millisecond)
}

// alive reports whether the resolver answers at all. It asks for the version
// name, which is served locally: nothing goes upstream, so a resolver that is up
// but has no working upstream still counts as alive. Check covers upstreams.
func alive(listen string) bool {
	_, ok := runningVersion(listen)
	return ok
}

// waitAlive polls the resolver until it answers or the attempts run out.
func waitAlive(listen string, attempts int, pause time.Duration) error {
	for i := range attempts {
		if alive(listen) {
			return nil
		}
		if i < attempts-1 {
			time.Sleep(pause)
		}
	}
	msg := fmt.Sprintf("резолвер box (%s) не отвечает после запуска (лог: %s)", listen, logPath())
	if hint := Diagnose(logTail(logPath(), 32<<10)); hint != "" {
		msg += "\n    " + hint
	}
	return errors.New(msg)
}

// writeFile replaces path in one step: the running resolver rereads the
// Corefile on its own and must never see half of it.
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
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// install is installLocked; tests replace it to stay away from launchd.
var install = installLocked

// EnsureCurrent brings the resolver to the config, so a service added to
// box.yaml is resolvable in the next session. The resolver is shared by every
// running session and machine, so a changed list is handed over through the
// reload plugin without a restart. The check runs under the lock: a second
// box starting at once finds the resolver already brought up by the first.
func EnsureCurrent(cfg *config.Config) error {
	want, version, err := render(cfg)
	if err != nil {
		return err
	}
	unlock, err := lock()
	if err != nil {
		return err
	}
	defer unlock()
	// A restart is still the only way to bring back a resolver that does not
	// answer, to load a config from before the reload plugin (no version), and to
	// make launchd reopen the log after it was rotated.
	running, ok := runningVersion(cfg.DNS.Listen)
	if !ok || running == "" || logFull(logPath()) {
		return install(cfg)
	}
	have, err := os.ReadFile(corefile())
	if err == nil && string(have) == want && running == version {
		return nil
	}
	err = reload(cfg.DNS.Listen, have, []byte(want), version)
	if errors.Is(err, errNotApplied) {
		fmt.Fprintf(os.Stderr, "box: резолвер не перечитал Corefile за %s — перезапускаю\n", reloadTimeout)
		return install(cfg)
	}
	return err
}

var (
	errNotApplied = errors.New("резолвер не перечитал Corefile")
	errRefused    = errors.New("резолвер box не принял новый Corefile")
)

// reload writes want and waits until the resolver answers with its version.
// A Corefile CoreDNS refuses is replaced back with have: the resolver keeps
// running the old config, and the file must match it, or the next start by
// launchd would fail on the broken one.
func reload(listen string, have, want []byte, version string) error {
	var from int64
	if fi, err := os.Stat(logPath()); err == nil {
		from = fi.Size()
	}
	if err := writeFile(corefile(), want); err != nil {
		return err
	}
	err := waitApplied(version,
		func() string { v, _ := runningVersion(listen); return v },
		func() string { return reloadFailure(logPath(), from) },
		reloadTimeout, 200*time.Millisecond)
	if errors.Is(err, errRefused) && have != nil {
		_ = writeFile(corefile(), have)
	}
	return err
}

// waitApplied polls the running version until it is want. A failure reported
// by the resolver ends the wait at once: CoreDNS does not retry a file it
// refused.
func waitApplied(want string, running, failure func() string, timeout, step time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if running() == want {
			return nil
		}
		if cause := failure(); cause != "" {
			return fmt.Errorf("%w (%s). Работает прежняя конфигурация, новые имена не резолвятся; проверьте services в box.yaml", errRefused, cause)
		}
		if time.Now().After(deadline) {
			return errNotApplied
		}
		time.Sleep(step)
	}
}

// What the reload plugin of CoreDNS 1.15 logs for a file with a syntax error
// (it keeps the old config and warns on every check) and for one that parses
// but does not start (it logs once and waits for the next change).
var reloadErr = regexp.MustCompile(`plugin/reload: Corefile (?:parse failed|changed but reload failed): (.+)`)

// reloadFailure returns the cause of the first failed reload logged after
// offset from, "" if there is none.
func reloadFailure(path string, from int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() >= from {
		_, _ = f.Seek(from, io.SeekStart)
	}
	data, _ := io.ReadAll(f)
	if m := reloadErr.FindSubmatch(data); m != nil {
		return strings.TrimPrefix(strings.TrimSpace(string(m[1])), "starting with listener file descriptors: ")
	}
	return ""
}

// runningVersion asks the resolver for the version of its Corefile. ok is
// false when the resolver does not answer at all; an empty version with ok
// means a config without the version name (NXDOMAIN from the catch-all, which
// needs no upstream, so a healthy resolver replies even with the network down).
var runningVersion = func(listen string) (version string, ok bool) {
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, network, listen)
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	txt, err := r.LookupTXT(ctx, versionName+".")
	var de *net.DNSError
	switch {
	case err == nil && len(txt) > 0:
		return txt[0], true
	case err == nil, errors.As(err, &de) && de.IsNotFound:
		return "", true
	}
	return "", false
}

// The resolver logs every query and nothing ever trimmed the file.
const maxLogSize = 8 << 20

// LogPath returns the path to the CoreDNS log file.
func LogPath() string { return logPath() }

func logPath() string { return filepath.Join(Home(), "logs", "dns.log") }

func logFull(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Size() > maxLogSize
}

// rotateLog moves a full log aside, keeping one previous file. The running
// resolver keeps writing to the moved file until it is restarted.
func rotateLog(path string) {
	if logFull(path) {
		_ = os.Rename(path, path+".1")
	}
}

func newResolver(listen string) *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, listen)
	}}
}

func lookupAndDiagnose(r *net.Resolver, ctx context.Context, listen, name string, corp bool) error {
	if _, err := r.LookupHost(ctx, name); err != nil {
		cause := err.Error()
		var de *net.DNSError
		if errors.As(err, &de) {
			cause = de.Err
		}
		msg := fmt.Sprintf("резолвер box (%s) не ответил для %s: %s", listen, name, cause)
		if corp {
			msg += "\n    это внутреннее имя: корпоративный DNS отвечает только в сети компании или через VPN"
		}
		if hint := Diagnose(logTail(logPath(), 32<<10)); hint != "" {
			msg += "\n    " + hint
		}
		return errors.New(msg)
	}
	return nil
}

// CheckPublic checks that a public name resolves through the box resolver,
// surfacing LaunchAgent/VPN forwarding errors from dns.log before a session starts.
func CheckPublic(cfg *config.Config) error {
	_, public := cfg.DNSNames()
	if len(public) == 0 {
		return nil
	}
	r := newResolver(cfg.DNS.Listen)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return lookupAndDiagnose(r, ctx, cfg.DNS.Listen, public[0], false)
}

// Check resolves an allowed and a forbidden name through the resolver. On
// failure the error names the box resolver (not the system one that Go's
// net.Resolver mentions) and carries the cause found in the resolver log.
func Check(cfg *config.Config) error {
	r := newResolver(cfg.DNS.Listen)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	corp, public := cfg.DNSNames()
	if len(corp) > 0 {
		if err := lookupAndDiagnose(r, ctx, cfg.DNS.Listen, corp[0], true); err != nil {
			return err
		}
	}
	if len(public) > 0 {
		if err := lookupAndDiagnose(r, ctx, cfg.DNS.Listen, public[0], false); err != nil {
			return err
		}
	}
	if _, err := r.LookupHost(ctx, "box-doctor-probe.example.org"); err == nil {
		return fmt.Errorf("резолвер ответил на имя вне списка — allowlist DNS не работает")
	}
	return nil
}

// logTail returns the last max bytes of a file ("" if unreadable).
func logTail(path string, max int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > max {
		_, _ = f.Seek(-max, io.SeekEnd)
	}
	data, _ := io.ReadAll(f)
	return string(data)
}

var forwardErr = regexp.MustCompile(`plugin/errors: .*\b(?:read|write) udp ([0-9.]+):\d+->([0-9.]+):\d+: (.+)$`)

// Diagnose turns the newest CoreDNS forwarding error in a log tail into a
// hint about the likely cause. The hints are what was observed in practice:
//   - "broken pipe" towards a LAN address: the resolver runs as a LaunchAgent and
//     macOS did not let it reach the local network (the same binary works from a
//     Terminal);
//   - "i/o timeout" while the source address is 198.18.0.0/15: the reply path goes
//     into a system VPN (fake-IP TUN), which drops the resolver's UDP.
func Diagnose(log string) string {
	var m []string
	for _, line := range strings.Split(log, "\n") {
		if x := forwardErr.FindStringSubmatch(line); x != nil {
			m = x // keep the newest
		}
	}
	if m == nil {
		return ""
	}
	src, dst, what := net.ParseIP(m[1]), net.ParseIP(m[2]), m[3]
	switch {
	case dst != nil && dst.IsPrivate() && (strings.Contains(what, "broken pipe") || strings.Contains(what, "no route to host")):
		return fmt.Sprintf("апстрим %s в локальной сети недоступен процессу LaunchAgent (%s). Скорее всего macOS не даёт ему доступ к «Локальной сети». Задайте публичный апстрим: dns.public в ~/.config/box/box.yaml, затем box setup", dst, what)
	case src != nil && inVPNFakeRange(src):
		return fmt.Sprintf("апстрим %s не отвечает (%s), исходящий адрес резолвера %s — системный VPN/TUN перехватывает его UDP. Добавьте апстрим, доступный напрямую (dns.public в ~/.config/box/box.yaml), затем box setup", dst, what, src)
	}
	return fmt.Sprintf("апстрим %s не отвечает: %s (лог: ~/.box/logs/dns.log)", dst, what)
}

func inVPNFakeRange(ip net.IP) bool {
	_, n, _ := net.ParseCIDR("198.18.0.0/15") // benchmarking range, used by VPN clients as TUN/fake-IP addresses
	return n.Contains(ip)
}
