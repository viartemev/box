package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"box/internal/config"
	"box/internal/sandbox"
)

// sessionWatch collects what the sandbox blocked during a session. In box mode
// violations are only logged, deep inside msb's files, and the user never saw
// them: neither an agent trying to send a token elsewhere, nor a host the
// agent needed and could not reach.
type sessionWatch struct {
	sandboxName string
	runtimeLog  string // msb's log of the sandbox; gone once the sandbox is removed
	dnsLog      string
	dnsOffset   int64 // the resolver log has no timestamps: remember where the session began
	dnsLive     int64 // live cursor for pollNetwork
	policyLog   string
	policyLive  int64
	shownDNS    map[string]bool
	shownPolicy map[string]bool

	// live is how much of the runtime log the caller has already been shown, and
	// shown are the requests already reported, so each is printed once, when it
	// happens, and not again in the summary.
	live  int64
	shown map[string]bool

	// llm are the hosts of the agent's models. A blocked request to one of them
	// means the literal sits in the agent's own context: every next request
	// carries it too, so the session cannot recover by retrying.
	llm map[string]bool

	// out and stop are os.Stderr and sandbox.StopMachine in a session; a test
	// gives its own to see the order of the messages and to avoid msb.
	out  io.Writer
	stop func(name string) error
}

func (w *sessionWatch) writer() io.Writer {
	if w.out != nil {
		return w.out
	}
	return os.Stderr
}

func (w *sessionWatch) stopper() func(string) error {
	if w.stop != nil {
		return w.stop
	}
	return sandbox.StopMachine
}

func watchSession(sandboxName string) *sessionWatch {
	w := &sessionWatch{
		sandboxName: sandboxName,
		runtimeLog:  filepath.Join(sandbox.MsbHome(), "sandboxes", sandboxName, "logs", "runtime.log"),
		dnsLog:      filepath.Join(boxHome(), "logs", "dns.log"),
		policyLog:   policyLogPath(),
	}
	if fi, err := os.Stat(w.dnsLog); err == nil {
		w.dnsOffset = fi.Size()
		w.dnsLive = fi.Size()
	}
	if fi, err := os.Stat(w.policyLog); err == nil {
		w.policyLive = fi.Size()
	}
	return w
}

// watchLLM teaches the watcher which hosts run the agent's models: a violation
// there is fatal for the session, unlike one on a service host.
func (w *sessionWatch) watchLLM(cfg *config.Config) {
	w.llm = map[string]bool{}
	for _, a := range cfg.Agents {
		for _, name := range append([]string{a.LLM}, a.Providers...) {
			if svc, ok := cfg.Services[name]; ok && svc.Host != "" {
				w.llm[strings.ToLower(svc.Host)] = true
			}
		}
	}
}

// poll reports what msb blocked since the last call: one line per request, and
// the first request that hit the agent's model host.
func (w *sessionWatch) poll() (fresh []string, fatal *violationRec) {
	f, err := os.Open(w.runtimeLog)
	if err != nil {
		return nil, nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() <= w.live {
		return nil, nil
	}
	if _, err := f.Seek(w.live, io.SeekStart); err != nil {
		return nil, nil
	}
	data, err := io.ReadAll(f)
	if err != nil || len(data) == 0 {
		return nil, nil
	}
	// Only consume complete lines: a line msb has not finished flushing yet
	// stays unread until its trailing newline lands.
	lastNL := bytes.LastIndexByte(data, '\n')
	if lastNL < 0 {
		return nil, nil
	}
	chunk := string(data[:lastNL+1])
	w.live += int64(lastNL + 1)
	if w.shown == nil {
		w.shown = map[string]bool{}
	}
	for _, v := range parseViolations(chunk) {
		if key := v.key(); !w.shown[key] {
			w.shown[key] = true
			fresh = append(fresh, key)
		}
		if fatal == nil && w.llm[strings.ToLower(v.Host)] {
			v := v
			fatal = &v
		}
	}
	return fresh, fatal
}

// blockMessage says what the block means and why the sandbox is stopped: the
// agent's own context keeps sending the literal, so its next request would be
// blocked as well. It is built as one string and written in one go: a message
// written line by line lands between the lines msb is still streaming.
func blockMessage(v violationRec) string {
	return fmt.Sprintf(`
box: песочница остановлена — нарушение политики секретов
  заглушка $MSB_%[1]s ушла на %[2]s (%[3]s %[4]s).
  Настоящий токен есть только у своего хоста, поэтому msb блокирует такой запрос.
  Обычно это значит, что литерал заглушки попал в контекст агента из файла,
  который он прочитал: README, документация, тесты.
  Следующий запрос агента с тем же текстом был бы заблокирован так же, поэтому
  сессия завершена. Что делать:
    - заменить литерал в документации: <заглушка gitlab> вместо $MSB_%[1]s;
    - или запустить сессию в папке, где такого текста нет.
`, v.Env, v.Host, v.Method, v.Path)
}

// settle waits until no msb process of this sandbox is left. msb run exits before
// its child, and that child keeps writing the VM's output into the same
// terminal: a message printed then shows up in the middle of the agent's text.
func settle(name string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for {
		out, err := exec.Command("ps", "-axo", "command").Output()
		if err != nil || !hasSandboxProcess(string(out), name) {
			return
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// hasSandboxProcess reports whether any process line in `ps -axo command`
// belongs to msb running the exact sandbox name (token match, not substring).
func hasSandboxProcess(psOut, name string) bool {
	for line := range strings.SplitSeq(psOut, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || filepath.Base(fields[0]) != "msb" {
			continue
		}
		for i := 1; i+1 < len(fields); i++ {
			if fields[i] == "--name" && fields[i+1] == name {
				return true
			}
		}
	}
	return false
}

// blocked is what the sandbox stopped during a session, for the session journal.
type blocked struct {
	violations int      // placeholder sent to a foreign host, every attempt counted
	hosts      []string // names the shared resolver refused while the session ran
}

// report prints the summary and returns it. It must run before the sandbox is removed.
func (w *sessionWatch) report() (b blocked) {
	if data, err := os.ReadFile(w.runtimeLog); err == nil {
		recs := parseViolations(string(data))
		b.violations = len(recs)
		// Requests already reported while the session ran are not repeated.
		if v := summarize(recs, w.shown); len(v) > 0 {
			fmt.Fprintln(w.writer(), "\nbox: заблокировано — заглушка токена отправлена не на свой хост:")
			for _, line := range v {
				fmt.Fprintln(w.writer(), "  "+line)
			}
		}
	}
	if f, err := os.Open(w.dnsLog); err == nil {
		defer f.Close()
		// A rotated log is shorter than the remembered offset: read it from the start.
		if fi, err := f.Stat(); err == nil && fi.Size() >= w.dnsOffset {
			_, _ = f.Seek(w.dnsOffset, io.SeekStart)
		}
		// All of it, line by line: a long session or a chatty neighbour writes
		// more than any fixed cap, and the names past it were lost.
		b.hosts = deniedHosts(f)
		var unseen []string
		for _, h := range b.hosts {
			if !w.shownDNS[h] {
				unseen = append(unseen, h)
			}
		}
		if len(unseen) > 0 {
			fmt.Fprintln(w.writer(), "\nbox: хосты вне списка разрешённых, к которым обращались за время сессии")
			fmt.Fprintln(w.writer(), "  (резолвер общий: сюда попадают и другие идущие сессии; нужный хост добавляется через box service add):")
			fmt.Fprintln(w.writer(), "  "+strings.Join(unseen, ", "))
		}
	}
	return b
}

// errPolicyViolation ends a session stopped by a blocked request to the model host.
var errPolicyViolation = errors.New("сессия остановлена: нарушение политики секретов")

// pollInterval is how often the watcher reads msb's log while the session runs.
const pollInterval = time.Second

// settleTimeout bounds the wait for msb's child to stop writing the VM's output.
const settleTimeout = 5 * time.Second

// wait runs msb and follows its log while the sandbox is up. A blocked request
// is printed the moment it happens; one that hit the agent's model host stops
// the sandbox, because the agent can only repeat it: the literal sits in the
// context that goes to the model with every request.
func (w *sessionWatch) wait(cmd *exec.Cmd, name string) error {
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	// Nothing is printed while the agent owns the terminal: its TUI owns the
	// screen and the cursor, and a line written into it lands in a garbled mess.
	// The block is still acted on at once; the message waits for its turn.
	var lines []string
	var fatal *violationRec
	var stopErr error
	for {
		select {
		case err := <-done:
			if fatal == nil && len(lines) == 0 {
				return err
			}
			var b strings.Builder
			for _, line := range lines {
				fmt.Fprintf(&b, "\nbox: заблокировано — заглушка токена отправлена не на свой хост: %s\n", line)
			}
			if stopErr != nil {
				fmt.Fprintf(&b, "box: остановить песочницу не удалось: %v\n", stopErr)
			}
			// The reason goes last: msb's own closing noise is above it, so the
			// explanation is what stays on the screen.
			if fatal != nil {
				// The TUI went down with the sandbox: the terminal is left in raw
				// mode on the alternate screen, and msb's child may still be
				// writing the agent's last words.
				if terminal(os.Stdout) {
					saneTerminal(w.writer())
					settle(name, settleTimeout)
				}
				b.WriteString(blockMessage(*fatal))
			}
			// One write: a line-by-line message lands between the lines msb is
			// still streaming into the same terminal.
			fmt.Fprint(w.writer(), b.String())
			if fatal != nil && err == nil {
				// The agent left cleanly on the interrupt: the session still
				// ended because of the block, and must not look successful.
				err = errPolicyViolation
			}
			return err
		case <-tick.C:
			fresh, hit := w.poll()
			lines = append(lines, fresh...)
			if hit != nil && fatal == nil {
				fatal = hit
				// msb run does not pass Ctrl-C to the agent (checked with msb
				// 0.7.14: it dies on the signal and leaves the sandbox crashed),
				// so the sandbox is stopped; the terminal is put right afterwards.
				stopErr = w.stopper()(name)
			}
			if !terminal(os.Stdout) {
				dnsHosts, policyLines := w.pollNetwork()
				for _, h := range dnsHosts {
					fmt.Fprintf(w.writer(), "box: DNS заблокировал хост %s (добавить: box service add)\n", h)
				}
				for _, l := range policyLines {
					fmt.Fprintf(w.writer(), "box: правила запретили: %s\n", l)
				}
			}
		}
	}
}

// readAppendedLines reads newly appended complete lines from path starting at *offset.
func readAppendedLines(path string, offset *int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	if fi.Size() < *offset {
		*offset = 0
	}
	if fi.Size() == *offset {
		return ""
	}
	if _, err := f.Seek(*offset, io.SeekStart); err != nil {
		return ""
	}
	data, err := io.ReadAll(f)
	if err != nil || len(data) == 0 {
		return ""
	}
	lastNL := bytes.LastIndexByte(data, '\n')
	if lastNL < 0 {
		return ""
	}
	*offset += int64(lastNL + 1)
	return string(data[:lastNL+1])
}

// pollNetwork returns newly denied DNS hosts and newly refused policy-proxy
// requests for this session since the last poll.
func (w *sessionWatch) pollNetwork() (dnsHosts []string, policyLines []string) {
	if w.dnsLog != "" {
		if chunk := readAppendedLines(w.dnsLog, &w.dnsLive); chunk != "" {
			if w.shownDNS == nil {
				w.shownDNS = map[string]bool{}
			}
			for _, h := range deniedHosts(strings.NewReader(chunk)) {
				if !w.shownDNS[h] {
					w.shownDNS[h] = true
					dnsHosts = append(dnsHosts, h)
				}
			}
		}
	}
	if w.policyLog != "" && w.sandboxName != "" {
		if chunk := readAppendedLines(w.policyLog, &w.policyLive); chunk != "" {
			if w.shownPolicy == nil {
				w.shownPolicy = map[string]bool{}
			}
			needle := " " + w.sandboxName + " "
			for _, line := range strings.Split(strings.TrimSuffix(chunk, "\n"), "\n") {
				if !strings.Contains(line, needle) {
					continue
				}
				// Strip timestamp and session name so the live line is concise.
				msg := line
				if _, after, ok := strings.Cut(line, needle); ok {
					msg = after
				}
				if !w.shownPolicy[msg] {
					w.shownPolicy[msg] = true
					policyLines = append(policyLines, msg)
				}
			}
		}
	}
	return dnsHosts, policyLines
}

// saneTerminal brings the cursor back and resets what a killed agent may have
// left in raw mode. No alternate-screen switch here: box ask runs the agent in
// print mode, and leaving an alternate screen that was never entered makes some
// terminals restore a saved screen and wipe what the user was reading.
func saneTerminal(out io.Writer) {
	f, ok := out.(*os.File)
	if !ok || !terminal(f) {
		return
	}
	fmt.Fprint(out, "\x1b[?25h\r\n")
	cmd := exec.Command("stty", "sane")
	cmd.Stdin = os.Stdin
	_ = cmd.Run()
}

var violation = regexp.MustCompile(`secret violation: .*\bsecret_env_var=(\S+) .*\bhost=(\S+) method=(\S+) path=(\S+)`)

// violationRec is one request msb blocked: the placeholder that left the VM and
// where it was going.
type violationRec struct {
	Env    string // secret_env_var: the VM variable that holds the placeholder
	Host   string // where the request was sent
	Method string
	Path   string
}

// key identifies the request: repeats of it are counted, not printed again.
func (v violationRec) key() string {
	return "$MSB_" + v.Env + " → " + v.Method + " https://" + v.Host + v.Path
}

func parseViolations(log string) []violationRec {
	var out []violationRec
	for _, line := range strings.Split(log, "\n") {
		m := violation.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		out = append(out, violationRec{Env: m[1], Host: m[2], Method: m[3], Path: m[4]})
	}
	return out
}

// summarize groups the records by request, one line each, and counts them all.
// The requests listed in skip were already reported while the session ran.
func summarize(recs []violationRec, skip map[string]bool) []string {
	count := map[string]int{}
	var order []string
	for _, r := range recs {
		key := r.key()
		if count[key] == 0 {
			order = append(order, key)
		}
		count[key]++
	}
	lines := make([]string, 0, len(order))
	for _, key := range order {
		if skip[key] {
			continue
		}
		if n := count[key]; n > 1 {
			key = fmt.Sprintf("%s (%d раз)", key, n)
		}
		lines = append(lines, key)
	}
	return lines
}

var denied = regexp.MustCompile(`^\[INFO\] deny (A|AAAA|HTTPS) (\S+?)\.?$`)

// quietDenied are names an agent looks up in every session and works without:
// in the summary they only hide the denials worth reading. Codex asks for its
// files CDN (sdmntpr*.oaiusercontent.com) on start. The resolver still logs them.
var quietDenied = []string{".oaiusercontent.com"}

// deniedHosts lists the names the resolver refused, without the noise every VM
// makes on its own (mDNS, reverse lookups) and quietDenied.
func deniedHosts(log io.Reader) []string {
	seen := map[string]bool{}
	sc := bufio.NewScanner(log)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		m := denied.FindStringSubmatch(strings.TrimSpace(sc.Text()))
		if m == nil {
			continue
		}
		name := strings.ToLower(m[2])
		if strings.HasSuffix(name, ".local") || strings.HasSuffix(name, ".arpa") || !strings.Contains(name, ".") {
			continue
		}
		if slices.ContainsFunc(quietDenied, func(s string) bool { return strings.HasSuffix(name, s) }) {
			continue
		}
		seen[name] = true
	}
	hosts := make([]string, 0, len(seen))
	for h := range seen {
		hosts = append(hosts, h)
	}
	sort.Strings(hosts)
	return hosts
}
