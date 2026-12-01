package config

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"box/internal/auth"
	"box/internal/policy"
)

func (c *Config) validate() error {
	var errs []string
	// The corporate upstream comes with a profile; without services
	// that resolve through it the resolver has no corp zone at all.
	corp, _ := c.DNSNames()
	for name, l := range map[string]Addrs{"corp": c.DNS.Corp, "public": c.DNS.Public} {
		switch {
		case len(l) > 0:
		case name == "public":
			errs = append(errs, "dns.public: нужен хотя бы один адрес")
		case len(corp) > 0:
			errs = append(errs, fmt.Sprintf("dns.corp: нужен хотя бы один адрес — его используют сервисы с dns: corp (%s). Обычно его задаёт профиль: box setup", strings.Join(corp, ", ")))
		}
		for _, addr := range l {
			// The upstream goes into the Corefile: an IP, optionally with a port,
			// and nothing a CoreDNS directive could be read from.
			if !upstreamAddr(addr) {
				errs = append(errs, fmt.Sprintf("dns.%s: апстрим — IP-адрес, можно с портом (1.1.1.1, 10.0.0.53:53, [::1]:53), получено %q", name, addr))
			}
		}
	}
	errs = append(errs, c.checkDNSGroups()...)
	for name, s := range c.Services {
		shape := s.Check(name)
		// The name goes into BOX_SERVICES, the agents' instruction files and
		// box service add's secret name.
		if !ServiceName.MatchString(name) {
			shape = append(shape, fmt.Sprintf("services.%q: имя сервиса — до 31 символа a-z0-9-, с буквы", name))
		}
		if s.DNS != "corp" && s.DNS != "public" {
			shape = append(shape, fmt.Sprintf("services.%s: dns должен быть corp или public", name))
		}
		errs = append(errs, shape...)
		// Without an explicit header list the token is substituted into any header
		// and comes back to the agent from echoing services (checked in the spike).
		if s.Secret != "" && (s.Env == "" || len(s.Headers) == 0) {
			errs = append(errs, fmt.Sprintf("services.%s: для секрета обязательны env и headers", name))
		}
		for _, m := range s.Modes {
			if _, ok := c.Modes[m]; !ok {
				errs = append(errs, fmt.Sprintf("services.%s: нет режима %q в modes", name, m))
			}
		}
		// The description goes into the agents' instruction files between the
		// box:services markers: one line, and no comment that could fake a marker.
		if !oneLine(s.Description) {
			errs = append(errs, fmt.Sprintf("services.%s: description — одна строка без <!--", name))
		}
		if s.Auth != "" {
			if _, err := auth.Get(s.Auth); err != nil {
				errs = append(errs, fmt.Sprintf("services.%s: %v", name, err))
			}
		}
		if _, err := regexp.Compile(s.TokenPattern); err != nil {
			errs = append(errs, fmt.Sprintf("services.%s: token_pattern: %v", name, err))
		}
	}
	errs = append(errs, c.checkEnv()...)
	errs = append(errs, c.checkSharedSecrets()...)
	errs = append(errs, c.checkSecretHosts()...)
	errs = append(errs, c.checkGo()...)
	errs = append(errs, c.checkToolchains()...)
	for _, name := range c.Docker.Services {
		if _, ok := c.Services[name]; !ok {
			errs = append(errs, fmt.Sprintf("docker.services: нет сервиса %q в services", name))
		}
	}
	// glab and box task in the VM work with one GitLab; git works with any number
	// of hosts, so a second GitLab is a service with git: true.
	for _, kind := range []string{"gitlab", "jira"} {
		if g := c.ServicesOfKind(kind); len(g) > 1 {
			errs = append(errs, fmt.Sprintf("kind: %s может быть только у одного сервиса, сейчас: %s%s", kind, strings.Join(g, ", "), map[string]string{"gitlab": " (для git на втором GitLab — git: true)"}[kind]))
		}
	}
	if w := c.Task.NotifyWebhook; w != "" {
		if u, err := url.Parse(w); err != nil || u.Scheme != "https" || u.Host == "" {
			errs = append(errs, "task.notify_webhook: нужен адрес https://…")
		}
	}
	if ns := c.Task.ForkNamespace; ns != "" && !validNamespace(ns) {
		errs = append(errs, fmt.Sprintf("task.fork_namespace: путь группы или учётки GitLab (буквы, цифры, _ . -, через /), получено %q", ns))
	}
	if !ImageRef.MatchString(c.Machine.Image) {
		errs = append(errs, fmt.Sprintf("machine.image: имя образа из a-z0-9._/:@-, не с дефиса: %q", c.Machine.Image))
	}
	errs = append(errs, c.checkGitHosts()...)
	errs = append(errs, c.checkAgents()...)
	errs = append(errs, c.checkTools()...)
	errs = append(errs, c.checkMCP()...)
	// The resolver answers for the sandboxes only: on another address it would
	// resolve the allowlist, and the corporate zone, for the whole network.
	if ap, err := netip.ParseAddrPort(c.DNS.Listen); err != nil || !ap.Addr().IsLoopback() || ap.Port() == 0 {
		errs = append(errs, fmt.Sprintf("dns.listen: нужен loopback-адрес с портом, например 127.0.0.1:5353, получено %q", c.DNS.Listen))
	}
	if err := CheckCPUs(c.Resources.CPUs); err != nil {
		errs = append(errs, "resources.cpus: "+err.Error())
	}
	for name, v := range map[string]string{"memory": c.Resources.Memory, "docker_disk": c.Resources.DockerDisk} {
		if err := CheckSize(v); err != nil {
			errs = append(errs, fmt.Sprintf("resources.%s: %v", name, err))
		}
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return errors.New("ошибки в конфиге:\n  " + strings.Join(errs, "\n  "))
	}
	return nil
}

// upstreamAddr accepts a DNS upstream: an IP address, optionally with a port.
func upstreamAddr(a string) bool {
	if _, err := netip.ParseAddr(a); err == nil {
		return true
	}
	ap, err := netip.ParseAddrPort(a)
	return err == nil && ap.Port() != 0
}

// checkDNSGroups refuses a host listed under both upstreams: the resolver has
// one zone per name, and which upstream answers would depend on the order of
// the Corefile — an internal name might go to a public resolver.
func (c *Config) checkDNSGroups() []string {
	var errs []string
	group := map[string]string{}   // host → dns
	service := map[string]string{} // host → first service with it
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		s := c.Services[name]
		for _, h := range s.Hosts() {
			if g, ok := group[h]; ok && g != s.DNS {
				errs = append(errs, fmt.Sprintf("services.%s: хост %s уже у сервиса %s с dns: %s — у одного имени один DNS", name, h, service[h], g))
				continue
			}
			group[h], service[h] = s.DNS, name
		}
	}
	return errs
}

// CheckCPUs and CheckSize validate resources. Flags and project profiles that
// override resources for one session get the same checks as box.yaml.
func CheckCPUs(n int) error {
	if n < 1 {
		return errors.New("нужно целое число от 1")
	}
	return nil
}

func CheckSize(v string) error {
	if !sizeValue.MatchString(v) {
		return fmt.Errorf("нужен размер вида 4G, получено %q", v)
	}
	return nil
}

// oneLine accepts text that goes into the agents' instruction files between
// the box:services markers: one line, and no comment that could fake a marker.
func oneLine(s string) bool {
	return !strings.ContainsAny(s, "\r\n") && !strings.Contains(s, "<!--")
}

// vmPath is a path in the agent's home in the VM. The image hooks expand "~"
// and write there as the agent user; ":" separates paths in BOX_INSTRUCTIONS.
var vmPath = regexp.MustCompile(`^~/[A-Za-z0-9._/-]+$`)

func validVMPath(p string) bool {
	return vmPath.MatchString(p) && !slices.Contains(strings.Split(p, "/"), "..")
}

// Names of things in the config. Each lands somewhere a stray character would
// break or inject something: msb arguments, the Corefile, a Dockerfile, the
// agents' instruction files, file names in ~/.box/state. They are checked on
// every load, so a hand-edited file or a profile gets what box service add,
// box agents add and box tools add check.
var (
	// AgentName goes into paths and msb volume names (state volumes,
	// ~/.config/box/home/<agent>) and into the bb machine's Dockerfile.
	AgentName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	// ServiceName is a key of services; box service add names the secret after it.
	ServiceName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
	// SecretName is a Keychain entry: box login <secret>, and file names in the
	// state directory (the rotation stamp, a token that the Keychain refused).
	SecretName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)
	// ImageRef is an image name as microsandbox and the bb Dockerfile take it:
	// it never starts with "-", which a command line would read as a flag.
	ImageRef = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:@-]{0,254}$`)
	// NamespacePath is a GitLab group or user path (task.fork_namespace): it
	// goes into git URLs and the API path of the fork.
	NamespacePath = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]*(/[A-Za-z0-9_.][A-Za-z0-9_.-]*)*$`)
	// SHA256Hex is a sha256 sum as tools and agents give it.
	SHA256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// validNamespace accepts a GitLab namespace path without "." or ".." elements.
func validNamespace(p string) bool {
	return NamespacePath.MatchString(p) && !slices.ContainsFunc(strings.Split(p, "/"), func(e string) bool {
		return e == "." || e == ".."
	})
}

// under reports whether VM path p is dir itself or inside it.
func under(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, dir+"/")
}

func (c *Config) checkAgents() []string {
	var errs []string
	fileOwner := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(c.Agents)) {
		a := c.Agents[name]
		if !AgentName.MatchString(name) {
			errs = append(errs, fmt.Sprintf("agents.%q: имя агента — до 31 символа a-z0-9-, с буквы (оно входит в имена томов и образов)", name))
		}
		errs = append(errs, a.checkState(name)...)
		// The first word is the binary box starts; an empty one would crash the session.
		if a.Image == "" || len(a.Command) == 0 || a.Command[0] == "" {
			errs = append(errs, fmt.Sprintf("agents.%s: нужны image и command", name))
		} else if !ImageRef.MatchString(a.Image) {
			errs = append(errs, fmt.Sprintf("agents.%s: image — имя образа из a-z0-9._/:@-, не с дефиса: %q", name, a.Image))
		}
		if !oneLine(a.Description) {
			errs = append(errs, fmt.Sprintf("agents.%s: description — одна строка", name))
		}
		if _, ok := MCPFormats[a.MCPConfig]; !ok && a.MCPConfig != "" && a.MCPConfig != "none" {
			errs = append(errs, fmt.Sprintf("agents.%s: mcp_config — %s или none", name, strings.Join(slices.Sorted(maps.Keys(MCPFormats)), ", ")))
		}
		if _, ok := c.Services[a.LLM]; !ok {
			errs = append(errs, fmt.Sprintf("agents.%s: llm %q — нет такого сервиса", name, a.LLM))
		}
		for _, p := range a.Providers {
			if _, ok := c.Services[p]; !ok {
				errs = append(errs, fmt.Sprintf("agents.%s: providers — нет сервиса %q", name, p))
			}
		}
		for _, p := range a.Instructions {
			if !validVMPath(p) {
				errs = append(errs, fmt.Sprintf("agents.%s: instructions — путь %q должен быть ~/… без ..", name, p))
			}
		}
		for _, vm := range slices.Sorted(maps.Keys(a.Files)) {
			f := a.Files[vm]
			if !validVMPath(vm) {
				errs = append(errs, fmt.Sprintf("agents.%s: files — путь %q должен быть ~/… без ..", name, vm))
			}
			if !within(f.From, Dir()) {
				errs = append(errs, fmt.Sprintf("agents.%s: files.%s — файл должен лежать в %s", name, vm, Dir()))
			}
			if f.Check != "" && f.Check != "pi-models" {
				errs = append(errs, fmt.Sprintf("agents.%s: files.%s — неизвестная проверка %q", name, vm, f.Check))
			}
			// A machine runs every agent: one VM path must mean one file.
			if other, ok := fileOwner[vm]; ok && c.Agents[other].Files[vm].From != f.From {
				errs = append(errs, fmt.Sprintf("agents.%s: files.%s — этот путь у агента %s уже с другим файлом", name, vm, other))
			}
			fileOwner[vm] = name
		}
		errs = append(errs, c.checkAgentEnv(name, a)...)
	}
	if _, ok := c.Agents[c.DefaultAgent]; !ok {
		errs = append(errs, fmt.Sprintf("default_agent: нет агента %q", c.DefaultAgent))
	}
	// A machine is one VM for all its agents: one variable must have one value.
	envOwner := map[string]string{}
	for _, name := range c.Machine.Agents {
		a, ok := c.Agents[name]
		if !ok {
			errs = append(errs, fmt.Sprintf("machine.agents: нет агента %q", name))
		}
		for _, k := range slices.Sorted(maps.Keys(a.Env)) {
			if other, ok := envOwner[k]; ok && c.Agents[other].Env[k] != a.Env[k] {
				errs = append(errs, fmt.Sprintf("agents.%s: env.%s — в машине эта переменная у агента %s уже с другим значением", name, k, other))
				continue
			}
			envOwner[k] = name
		}
	}
	return errs
}

// checkState keeps the persistent directories apart from what box writes at
// every start: an instruction file in the volume would let the agent change
// the instructions of the next session, not only its history.
func (a Agent) checkState(name string) []string {
	if len(a.State) == 0 {
		return nil
	}
	var errs []string
	own := append(slices.Clone(a.Instructions), slices.Sorted(maps.Keys(a.Files))...)
	for i, p := range a.State {
		// The hook turns each path into a symlink: no "." or trailing "/" either.
		if !validVMPath(p) || path.Clean(p) != p {
			errs = append(errs, fmt.Sprintf("agents.%s: state — путь %q должен быть ~/… без ..", name, p))
			continue
		}
		for _, q := range a.State[:i] {
			if under(p, q) || under(q, p) {
				errs = append(errs, fmt.Sprintf("agents.%s: state — пути %s и %s вложены друг в друга", name, q, p))
			}
		}
		for _, f := range own {
			if under(f, p) {
				errs = append(errs, fmt.Sprintf("agents.%s: state — в %s лежит %s, его box пишет заново в каждой сессии", name, p, f))
			}
		}
	}
	return errs
}

// checkAgentEnv keeps the agent's plain variables off the ones box sets and
// off the services' variables: the agent's value would replace a placeholder,
// and the service would stop working in its sessions.
func (c *Config) checkAgentEnv(name string, a Agent) []string {
	var errs []string
	services := map[string]string{}
	for _, sn := range slices.Sorted(maps.Keys(c.Services)) {
		s := c.Services[sn]
		if s.Env != "" {
			services[s.Env] = sn
		}
		for k := range s.Expose {
			services[k] = sn
		}
	}
	for _, k := range slices.Sorted(maps.Keys(a.Env)) {
		switch {
		case !envName.MatchString(k):
			errs = append(errs, fmt.Sprintf("agents.%s: env — имя переменной из букв, цифр и _: %q", name, k))
		case reservedEnvName(k) || strings.HasPrefix(k, "BOX_"):
			errs = append(errs, fmt.Sprintf("agents.%s: env.%s — переменная занята box или системой", name, k))
		case services[k] != "":
			errs = append(errs, fmt.Sprintf("agents.%s: env.%s — это переменная сервиса %s", name, k, services[k]))
		}
		if strings.ContainsAny(a.Env[k], "\r\n\x00") {
			errs = append(errs, fmt.Sprintf("agents.%s: env.%s — значение в одну строку", name, k))
		}
	}
	return errs
}

// ToolName is the command a tool is called by in the VM.
var ToolName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,30}$`)

func (c *Config) checkTools() []string {
	var errs []string
	for _, name := range slices.Sorted(maps.Keys(c.Tools)) {
		t := c.Tools[name]
		if !ToolName.MatchString(name) {
			errs = append(errs, fmt.Sprintf("tools.%s: имя — команда из a-z0-9_-", name))
		}
		if !strings.HasPrefix(t.URL, "https://") {
			errs = append(errs, fmt.Sprintf("tools.%s: url должен быть https://", name))
		}
		if !SHA256Hex.MatchString(t.SHA256) {
			errs = append(errs, fmt.Sprintf("tools.%s: sha256 обязателен (64 hex-символа)", name))
		}
		if kind, err := ToolArchive(t.URL); err != nil {
			errs = append(errs, fmt.Sprintf("tools.%s: %v", name, err))
		} else if t.Dir && kind == "" {
			errs = append(errs, fmt.Sprintf("tools.%s: dir — только для архива (.tar.gz, .tar.xz, .zip)", name))
		}
		if t.Bin != "" && (filepath.IsAbs(t.Bin) || slices.Contains(strings.Split(t.Bin, "/"), "..")) {
			errs = append(errs, fmt.Sprintf("tools.%s: bin — путь внутри архива без ..", name))
		}
		if !oneLine(t.Description) {
			errs = append(errs, fmt.Sprintf("tools.%s: description — одна строка без <!--", name))
		}
		for _, s := range t.Services {
			if _, ok := c.Services[s]; !ok {
				errs = append(errs, fmt.Sprintf("tools.%s: нет сервиса %q", name, s))
			}
		}
	}
	return errs
}

// MCPName is the name of an MCP server: a key in the agents' configs (TOML
// table, tool prefix), so only what all of them accept.
var MCPName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,30}$`)

// checkMCP keeps every MCP server on its service's host and port: msb
// substitutes the token only for that host, and a server elsewhere would get
// the placeholder, which is a violation, or be blocked by the allowlist.
func (c *Config) checkMCP() []string {
	var errs []string
	for _, name := range slices.Sorted(maps.Keys(c.MCP)) {
		m := c.MCP[name]
		bad := func(format string, a ...any) {
			errs = append(errs, fmt.Sprintf("mcp.%s: ", name)+fmt.Sprintf(format, a...))
		}
		if !MCPName.MatchString(name) {
			bad("имя — строчные латинские буквы, цифры, _ и -")
		}
		if m.Transport != "http" && m.Transport != "sse" {
			bad("transport — http или sse")
		}
		svc, ok := c.Services[m.Service]
		if !ok {
			bad("нет сервиса %q в services", m.Service)
		}
		u, err := url.Parse(m.URL)
		port := ""
		if err == nil {
			if port = u.Port(); port == "" {
				port = "443"
			}
		}
		// The URL goes into JSON and TOML configs in the VM: no quotes or spaces to escape.
		switch {
		case err != nil || u.Scheme != "https" || u.Hostname() == "":
			bad("url — https://<хост сервиса>/…")
		case strings.ContainsAny(m.URL, " \t\r\n\"'\\`<>"):
			bad("url — без пробелов, кавычек и \\")
		case u.User != nil:
			bad("url — без логина и пароля")
		case UnsafeBaseURL(m.URL) != "":
			bad("url %s: токен — только в заголовке, его подставит box", UnsafeBaseURL(m.URL))
		case ok && u.Hostname() != svc.Host:
			bad("хост %s не совпадает с хостом сервиса %s (%s): токен подставляется только для него", u.Hostname(), m.Service, svc.Host)
		case ok && port != strconv.Itoa(svc.TCPPort()):
			bad("порт %s, а сервис %s открыт на %d", port, m.Service, svc.TCPPort())
		}
	}
	return errs
}

// ToolArchive tells the archive format of a tool by its URL: "tar.gz",
// "tar.xz", "zip", "tar", or "" for a plain binary. Other archives are an
// error: installed as a binary, they would only fail in the VM.
func ToolArchive(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	base := strings.ToLower(path.Base(u.Path))
	for _, f := range []struct{ suffix, kind string }{
		{".tar.gz", "tar.gz"}, {".tgz", "tar.gz"},
		{".tar.xz", "tar.xz"}, {".txz", "tar.xz"},
		{".zip", "zip"}, {".tar", "tar"},
	} {
		if strings.HasSuffix(base, f.suffix) {
			return f.kind, nil
		}
	}
	for _, suffix := range []string{".tar.bz2", ".tbz2", ".tbz", ".tar.zst", ".tzst", ".tar.lz", ".tar.lzma",
		".7z", ".rar", ".gz", ".xz", ".bz2", ".zst", ".deb", ".rpm", ".apk", ".pkg", ".dmg"} {
		if strings.HasSuffix(base, suffix) {
			return "", fmt.Errorf("формат %s не поддерживается: нужен .tar.gz, .tar.xz, .zip или бинарник", suffix)
		}
	}
	// The format is told by the path alone. With parameters it may be in them
	// (?file=x.tar.gz): installed as a binary, an archive would fail only in the VM.
	if u.RawQuery != "" {
		return "", errors.New("по адресу с параметрами (?…) не понять, архив это или бинарник: нужен адрес, путь которого кончается на имя файла (.tar.gz, .tar.xz, .zip или бинарник без параметров)")
	}
	return "", nil
}

func within(path, dir string) bool {
	return strings.HasPrefix(filepath.Clean(path), filepath.Clean(dir)+"/")
}

var (
	hostLabel  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	allDigits  = regexp.MustCompile(`^[0-9]+$`)
	envName    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	headerName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]*$`)
	schemeWord = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
	sizeValue  = regexp.MustCompile(`^[0-9]+[KMGT]$`)
)

// forbiddenHeaders frame or route the request (Host, Content-Length,
// Transfer-Encoding, Connection) or come back from the server (Cookie):
// substituting a token there breaks the request or hands the token back.
var forbiddenHeaders = map[string]bool{
	"host": true, "cookie": true, "content-length": true, "transfer-encoding": true, "connection": true,
}

// validHostName accepts a DNS name: dot-separated labels of a-z0-9- that
// neither start nor end with "-", at least two of them, and a last label that
// is not all digits — "127.1" is an IP address to every resolver library.
func validHostName(h string) bool {
	labels := strings.Split(h, ".")
	if len(h) > 253 || len(labels) < 2 || allDigits.MatchString(labels[len(labels)-1]) {
		return false
	}
	for _, l := range labels {
		if !hostLabel.MatchString(l) {
			return false
		}
	}
	return true
}

// echoHosts return what they receive, including a substituted token.
var echoHosts = []string{"httpbin.org", "webhook.site", "pastebin.com", "requestbin.com", "postman-echo.com", "ngrok.io"}

// EchoHost reports whether host is a known service that sends requests back.
func EchoHost(host string) bool {
	for _, e := range echoHosts {
		if host == e || strings.HasSuffix(host, "."+e) {
			return true
		}
	}
	return false
}

// Check validates the shape of one service. It runs on every load, so a file
// edited by hand gets the same checks as `box service add`: these values go
// into msb's command line and into the resolver's config.
func (s Service) Check(name string) []string {
	var errs []string
	bad := func(format string, a ...any) {
		errs = append(errs, fmt.Sprintf("services.%s: ", name)+fmt.Sprintf(format, a...))
	}
	if s.Host == "" {
		bad("нет host")
	} else if e := s.checkHost("host", s.Host); e != "" {
		bad("%s", e)
	}
	for i, h := range s.Also {
		switch e := s.checkHost("also", h); {
		case e != "":
			bad("%s", e)
		case h == s.Host || slices.Contains(s.Also[:i], h):
			bad("also — %s уже есть среди хостов сервиса", h)
		}
	}
	if s.Kind != "" && s.Kind != "gitlab" && s.Kind != "jira" {
		bad("kind — gitlab, jira или пусто")
	}
	// The image reads this one name: git's credential helper, ~/.netrc for Go
	// and glab. Under another name they would silently go without a token.
	if s.Kind == "gitlab" && s.Env != "" && s.Env != GitLabEnv {
		bad("env должен быть %s, а не %s: у kind: gitlab на эту переменную настроены git, go и glab в VM", GitLabEnv, s.Env)
	}
	// Rotation looks for exactly "gitlab-pat": a typo would silently leave the
	// agent's PAT living out its full term instead of a day.
	switch s.Rotate {
	case "":
	case "gitlab-pat":
		if s.Secret == "" {
			bad("rotate: gitlab-pat без secret — перевыпускать нечего")
		}
	default:
		bad("rotate — gitlab-pat или пусто, получено %q", s.Rotate)
	}
	switch {
	case s.Port < 0 || s.Port > 65535:
		bad("port — число от 1 до 65535")
	case s.Secret != "" && s.TCPPort() != 443:
		bad("токен подставляется только на порту 443; для порта %d уберите secret", s.Port)
	case s.HasRules() && s.TCPPort() != 443:
		// Only port 443 is intercepted: elsewhere the proxy would see the agent's own TLS.
		bad("правила allow и deny работают только на порту 443")
	}
	for field, rules := range map[string][]string{"allow": s.Allow, "deny": s.Deny} {
		if _, err := policy.ParseRules(rules); err != nil {
			for _, line := range strings.Split(err.Error(), "\n") {
				bad("%s: %s", field, line)
			}
		}
	}
	if s.Secret != "" && !SecretName.MatchString(s.Secret) {
		// It names a Keychain entry and files in ~/.box/state.
		bad("secret — имя из латинских букв, цифр, _ и -, до 63 символов: %q", s.Secret)
	}
	if s.Env != "" && !envName.MatchString(s.Env) {
		bad("env — имя переменной из букв, цифр и _: %q", s.Env)
	}
	for _, k := range slices.Sorted(maps.Keys(s.Expose)) {
		// Both go to msb's command line and the VM's environment as KEY=value.
		if !envName.MatchString(k) {
			bad("expose — имя переменной из букв, цифр и _: %q", k)
		}
		if strings.ContainsAny(s.Expose[k], "\r\n\x00") {
			bad("expose.%s — значение в одну строку", k)
		}
	}
	for _, h := range s.Headers {
		switch {
		case !headerName.MatchString(h):
			bad("некорректное имя заголовка %q", h)
		case forbiddenHeaders[strings.ToLower(h)]:
			// The token would go where the request is routed or framed, or into
			// a cookie the server may echo back in Set-Cookie.
			bad("заголовок %s не годится для токена", h)
		}
	}
	if s.Scheme != "" && !schemeWord.MatchString(s.Scheme) {
		bad("scheme — одно слово из латинских букв, цифр и -, например Bearer: %q", s.Scheme)
	}
	switch {
	case s.Auth == auth.Command && len(s.TokenCommand) == 0:
		bad("auth: command — нужен token_command: [команда, аргументы…]")
	case s.Auth == auth.Command && s.Secret == "":
		bad("auth: command — нужен secret: имя токена, как у токена из Keychain")
	case s.Auth != auth.Command && len(s.TokenCommand) > 0:
		bad("token_command работает только с auth: command")
	case len(s.TokenCommand) > 0 && s.TokenCommand[0] == "":
		bad("token_command — первое слово пустое")
	}
	if s.Auth != "" && s.Rotate != "" {
		bad("rotate — только для токена из Keychain, без auth")
	}
	if s.TokenURL != "" {
		// It is printed for the user to open, with a token at hand.
		if u, err := url.Parse(s.TokenURL); err != nil || u.Scheme != "https" || u.Host == "" || !oneLine(s.TokenURL) {
			bad("token_url — адрес https://…: %q", s.TokenURL)
		}
	}
	switch {
	case s.Verify == "":
	case s.Secret == "" || !s.InKeychain():
		bad("verify — только для токена из Keychain: проверять нечего")
	case !strings.HasPrefix(s.Verify, "/") || strings.ContainsAny(s.Verify, " \t\r\n#"):
		bad("verify — путь запроса от корня хоста, например /rest/api/2/myself: %q", s.Verify)
	}
	switch {
	case len(s.LoginCommand) == 0:
	case s.Secret == "":
		bad("login_command — только для сервиса с токеном")
	case s.LoginCommand[0] == "":
		bad("login_command — первое слово пустое")
	case s.TokenPattern == "" && s.Auth == "":
		// The whole screen of an interactive tool is not a token.
		bad("login_command — нужен token_pattern (токен ищется в выводе) или auth (вход забирает схема)")
	}
	if s.User != "" {
		switch {
		case s.Secret == "":
			bad("user — только для сервиса с токеном")
		// The login goes into a VM variable and the agents' instruction files;
		// Basic auth cannot carry a colon in it.
		case strings.ContainsAny(s.User, " \t\r\n:") || strings.Contains(s.User, "<!--"):
			bad("user — логин без пробелов и двоеточий")
		case s.Scheme != "" && !strings.EqualFold(s.Scheme, "Basic"):
			bad("user — для scheme: Basic, а не %s", s.Scheme)
		}
	}
	// git sends the placeholder as Basic in Authorization: msb substitutes it only
	// in the listed headers, so without that header git gets a 401.
	if s.Git && (s.Secret == "" || s.Env == "" || !slices.ContainsFunc(s.Headers, func(h string) bool {
		return strings.EqualFold(h, "Authorization")
	})) {
		bad("git: true — нужны secret, env и Authorization в headers: git отправляет токен в Authorization (Basic)")
	}
	switch {
	case s.GitUser == "":
	case !s.GitHost():
		bad("git_user — только вместе с git: true")
	case !gitUser.MatchString(s.GitUser):
		// The login goes into ~/.netrc and the credential helper's output line by line.
		bad("git_user — логин из букв, цифр и . _ @ -: %q", s.GitUser)
	}
	if len(s.GoPrivate) > 0 && !s.GitHost() {
		bad("go_private — только вместе с git: true")
	}
	for _, p := range s.GoPrivate {
		// GOPRIVATE is a comma-separated list of path.Match patterns; a pattern on
		// another host would send that host's modules past the proxy.
		host, _, _ := strings.Cut(p, "/")
		_, err := path.Match(p, "")
		switch {
		case p == "" || strings.ContainsAny(p, ", \t\r\n") || err != nil:
			bad("go_private — шаблон пути модуля без запятых и пробелов: %q", p)
		case host != s.Host:
			bad("go_private — шаблон должен начинаться с хоста сервиса %s: %q", s.Host, p)
		}
	}
	return errs
}

var gitUser = regexp.MustCompile(`^[A-Za-z0-9._@-]+$`)

// checkGitHosts keeps one service per git host: the credential helper picks the
// placeholder by host, and two of them would leave the choice to chance.
func (c *Config) checkGitHosts() []string {
	var errs []string
	owner := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		s := c.Services[name]
		if !s.GitHost() {
			continue
		}
		if other, ok := owner[s.Host]; ok {
			errs = append(errs, fmt.Sprintf("services.%s: git на хосте %s уже у сервиса %s", name, s.Host, other))
			continue
		}
		owner[s.Host] = name
	}
	return errs
}

// checkHost explains what is wrong with one host name of the service ("" if
// nothing). The also hosts get no token, but the echo check stays for them as
// for host: a service with a secret should not list a host that echoes requests.
func (s Service) checkHost(field, h string) string {
	switch {
	case strings.Contains(h, "*"):
		return fmt.Sprintf("%s — маски не поддерживаются, перечислите имена: %q", field, h)
	case net.ParseIP(h) != nil || allDigits.MatchString(h[strings.LastIndex(h, ".")+1:]):
		return fmt.Sprintf("%s — имя, а не IP-адрес: список разрешённых хостов работает по именам", field)
	case !validHostName(h):
		return fmt.Sprintf("%s — имя хоста без схемы, порта и пути, строчными буквами: %q", field, h)
	// .invalid never resolves (RFC 6761); the resolver keeps its config version there.
	case strings.HasSuffix(h, ".invalid"):
		return fmt.Sprintf("%s в зоне .invalid: она не резолвится, а резолвер box держит в ней служебное имя", field)
	case s.Secret != "" && EchoHost(h):
		return fmt.Sprintf("%s возвращает запрос обратно вместе с подставленным токеном", h)
	}
	return ""
}

// reservedEnv are VM variables that box or the system sets itself. A service
// variable with such a name would replace them with a placeholder.
var reservedEnv = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "SHELL": true, "TERM": true, "LANG": true,
	"PWD": true, "HOSTNAME": true, "TMPDIR": true, "LD_PRELOAD": true, "LD_LIBRARY_PATH": true,
	"CODEX_HOME": true, "PI_CODING_AGENT_DIR": true, "GITLAB_HOST": true,
	"BOX_AGENT": true, "BOX_MODE": true, "BOX_MOUNT": true, "BOX_DOCKER": true, "BOX_REPO": true, "BOX_PROMPT": true,
	"BOX_FORK_NAMESPACE": true, "BOX_GITLAB_HOST": true, "BOX_GIT_HOSTS": true, "BOX_SERVICES": true, "BOX_FILES": true,
	"BOX_INSTRUCTIONS": true, "BOX_TOOLS": true, "BOX_STATE": true, "BOX_STATE_DIR": true, "BOX_HOME_LAYERS": true,
	"BOX_MCP": true, "BOX_MCP_CONFIG": true, "BOX_READ_ONLY": true,
	"BOX_CODEX_ACCOUNT_ID": true, "BOX_CODEX_ID_TOKEN": true,
	"GOPROXY": true, "GOSUMDB": true, "GOPRIVATE": true, "GOCACHE": true, "GOMODCACHE": true, "BOX_GO_CACHE": true,
	"BOX_TOOLCHAINS": true, "BOX_TOOLCHAIN_CACHES": true,
	"LOGNAME": true, "MAIL": true, "TZ": true, "BASH_ENV": true, "ENV": true, "IFS": true,
	// Whom TLS in the VM trusts: msb's interception CA is installed in the image.
	"NODE_EXTRA_CA_CERTS": true, "REQUESTS_CA_BUNDLE": true, "CURL_CA_BUNDLE": true, "GIT_SSL_CAINFO": true,
	"GIT_SSL_NO_VERIFY": true, "NODE_TLS_REJECT_UNAUTHORIZED": true,
}

// proxyEnv route the traffic of most HTTP clients; they read either case.
var proxyEnv = map[string]bool{"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true, "NO_PROXY": true, "FTP_PROXY": true}

// reservedEnvName reports whether a VM variable belongs to box or the system:
// a service, agent or toolchain variable of that name would replace it. Proxy
// variables would route the agent's traffic, SSL_CERT_* choose whom TLS
// trusts, LD_* and DYLD_* load code into every process. BOX_* is checked by
// the callers: built-in services and box pi import use it.
func reservedEnvName(k string) bool {
	u := strings.ToUpper(k)
	return reservedEnv[k] || proxyEnv[u] || strings.HasPrefix(k, "MSB_") ||
		strings.HasPrefix(u, "LD_") || strings.HasPrefix(u, "DYLD_") || strings.HasPrefix(u, "SSL_CERT_")
}

// piProviderEnv is the variable box pi import gives a pi provider's key
// (BOX_PI_<PROVIDER>_KEY): the one BOX_* name of a service outside the built-in config.
var piProviderEnv = regexp.MustCompile(`^BOX_PI_[A-Z0-9_]+_KEY$`)

// boxEnvAllowed reports whether service name may use the BOX_* variable k: only
// the built-in services that have it (BOX_CODEX_ACCESS, BOX_PI_ANTHROPIC) and
// the providers of box pi import. Any other BOX_* name may be box's own,
// now or in a later version.
func boxEnvAllowed(name, k string) bool {
	if piProviderEnv.MatchString(k) {
		return true
	}
	s, ok := builtinServices()[name]
	return ok && (s.Env == k || slices.Contains(slices.Sorted(maps.Keys(s.Expose)), k))
}

// builtinServices are the services of default.yaml, parsed once.
var builtinServices = sync.OnceValue(func() map[string]Service {
	c, err := Builtin()
	if err != nil {
		return nil
	}
	return c.Services
})

// ToolchainName is a toolchain's name: it goes into msb volume names and paths.
var ToolchainName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// cachePath is a toolchain cache in the VM. box-entry splits the list of them
// on ":" and "=", and bind-mounts the volume there as root.
var cachePath = regexp.MustCompile(`^/home/agent/[A-Za-z0-9._/-]+$`)

// checkToolchains keeps registry URLs on the toolchain's own services (any
// other host is blocked anyway, and the error would be about the allowlist)
// and keeps its variables apart from those of box and the services.
func (c *Config) checkToolchains() []string {
	var errs []string
	owner := map[string]string{} // variable → who sets it
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		s := c.Services[name]
		if s.Env != "" {
			owner[s.Env] = "сервиса " + name
		}
		for k := range s.Expose {
			owner[k] = "сервиса " + name
		}
	}
	caches := map[string]string{} // cache path → toolchain
	for _, name := range slices.Sorted(maps.Keys(c.Toolchains)) {
		t := c.Toolchains[name]
		bad := func(format string, a ...any) {
			errs = append(errs, fmt.Sprintf("toolchains.%s: ", name)+fmt.Sprintf(format, a...))
		}
		switch {
		case name == "go":
			bad("Go настраивается разделом go")
		case !ToolchainName.MatchString(name):
			bad("имя — из a-z0-9-, с буквы")
		}
		if len(t.Services) == 0 {
			bad("нужен хотя бы один сервис в services")
		}
		for _, s := range t.Services {
			if _, ok := c.Services[s]; !ok {
				bad("нет сервиса %q", s)
			}
		}
		for field, env := range map[string]map[string]string{"env": t.Env, "off_env": t.OffEnv} {
			for _, k := range slices.Sorted(maps.Keys(env)) {
				switch {
				case !envName.MatchString(k):
					bad("%s: имя переменной из букв, цифр и _: %q", field, k)
				case reservedEnvName(k) || strings.HasPrefix(k, "BOX_"):
					bad("%s: переменная %s занята box или системой", field, k)
				case owner[k] != "" && owner[k] != "toolchain "+name:
					bad("%s: переменная %s уже у %s", field, k, owner[k])
				default:
					owner[k] = "toolchain " + name
				}
				for _, reason := range c.toolchainURLs(t, env[k]) {
					bad("%s.%s: %s", field, k, reason)
				}
			}
		}
		if t.Cache != "" {
			switch {
			case !cachePath.MatchString(t.Cache) || path.Clean(t.Cache) != t.Cache:
				bad("cache — путь в VM под /home/agent/, без .., // и / в конце: %q", t.Cache)
			default:
				for p, other := range caches {
					if p == t.Cache || strings.HasPrefix(p, t.Cache+"/") || strings.HasPrefix(t.Cache, p+"/") {
						bad("cache пересекается с кешем toolchain %s", other)
					}
				}
				caches[t.Cache] = name
			}
		}
		if t.CacheVolumes < 0 {
			bad("cache_volumes: не меньше 0")
		}
	}
	return errs
}

// toolchainURLs checks the URLs in a variable's value (a list is split on
// spaces): each must be http(s) to a host and port of one of the toolchain's
// services, and carry no login — the value is visible in the VM.
func (c *Config) toolchainURLs(t Toolchain, value string) []string {
	var errs []string
	for _, f := range strings.Fields(value) {
		if !strings.Contains(f, "://") {
			continue
		}
		u, err := url.Parse(f)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
			errs = append(errs, fmt.Sprintf("нужен адрес http(s)://хост/…, получено %q", f))
			continue
		}
		if reason := UnsafeBaseURL(f); reason != "" {
			errs = append(errs, "адрес "+reason+": в VM переменная видна как есть")
		}
		port := 443
		if u.Scheme == "http" {
			port = 80
		}
		if p := u.Port(); p != "" {
			port, _ = strconv.Atoi(p)
		}
		known := false
		for _, s := range t.Services {
			svc, ok := c.Services[s]
			known = known || ok && svc.Host == u.Hostname() && svc.TCPPort() == port
		}
		if !known {
			errs = append(errs, fmt.Sprintf("%s:%d — не хост и порт сервисов toolchain (%s)", u.Hostname(), port, strings.Join(t.Services, ", ")))
		}
	}
	return errs
}

// checkGo keeps GOPROXY and GOSUMDB on hosts that a service lets through:
// otherwise every module fetch would fail with an allowlist error.
func (c *Config) checkGo() []string {
	var errs []string
	known := func(host string) bool {
		for _, s := range c.Services {
			if slices.Contains(s.Hosts(), host) {
				return true
			}
		}
		return false
	}
	if c.Go.Proxy != "" {
		switch host := c.Go.ProxyHost(); {
		case host == "" || strings.Contains(c.Go.Proxy, ","):
			errs = append(errs, "go.proxy: один https-адрес, без списка и direct")
		case UnsafeBaseURL(c.Go.Proxy) != "":
			// GOPROXY is visible in the VM as it is.
			errs = append(errs, "go.proxy "+UnsafeBaseURL(c.Go.Proxy)+": в VM переменная видна как есть")
		case !known(host):
			errs = append(errs, fmt.Sprintf("go.proxy: хоста %s нет в services", host))
		}
	}
	if f := strings.Fields(c.Go.SumDB); len(f) > 1 && UnsafeBaseURL(f[1]) != "" {
		errs = append(errs, "go.sumdb: адрес "+UnsafeBaseURL(f[1])+": в VM переменная видна как есть")
	}
	if host := c.Go.SumDBHost(); host != "" && !known(host) {
		errs = append(errs, fmt.Sprintf("go.sumdb: хоста %s нет в services", host))
	}
	if c.Go.CacheVolumes < 0 {
		errs = append(errs, "go.cache_volumes: не меньше 0")
	}
	return errs
}

// checkEnv keeps service variables apart: the placeholder is derived from the
// variable name ("$MSB_"+env), so two services with one variable would share a
// placeholder, and msb could substitute one service's token for the other's host.
func (c *Config) checkEnv() []string {
	var errs []string
	owner := map[string]string{}
	claim := func(name, env string) {
		switch {
		case reservedEnvName(env) || strings.HasPrefix(env, "BOX_") && !boxEnvAllowed(name, env):
			errs = append(errs, fmt.Sprintf("services.%s: переменная %s занята box или системой", name, env))
		case owner[env] != "":
			errs = append(errs, fmt.Sprintf("services.%s: переменная %s уже у сервиса %s", name, env, owner[env]))
		default:
			owner[env] = name
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		s := c.Services[name]
		if s.Env != "" {
			claim(name, s.Env)
		}
		for _, k := range slices.Sorted(maps.Keys(s.Expose)) {
			claim(name, k)
		}
		if u := s.UserEnv(); u != "" {
			claim(name, u)
		}
	}
	return errs
}

// checkSharedSecrets keeps a secret shared by services (anthropic and
// anthropic-pi share "claude") one value: with different schemes the session
// would hand out whichever service happened to come first.
func (c *Config) checkSharedSecrets() []string {
	var errs []string
	first := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		s := c.Services[name]
		if s.Secret == "" {
			continue
		}
		other, ok := first[s.Secret]
		if !ok {
			first[s.Secret] = name
			continue
		}
		o := c.Services[other]
		if o.Auth != s.Auth || !slices.Equal(o.TokenCommand, s.TokenCommand) {
			errs = append(errs, fmt.Sprintf("services.%s: секрет %s уже у сервиса %s с другими auth или token_command", name, s.Secret, other))
		}
	}
	return errs
}

// checkSecretHosts keeps a secret on one host. Each service hands its token to
// msb for its own host, so a second service with the same secret on another
// host (a typo, a profile, a copied entry) would send the token there too.
// Services that share a secret legitimately (anthropic and anthropic-pi) talk
// to the same host.
func (c *Config) checkSecretHosts() []string {
	var errs []string
	first := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		s := c.Services[name]
		if s.Secret == "" {
			continue
		}
		other, ok := first[s.Secret]
		if !ok {
			first[s.Secret] = name
			continue
		}
		if h := c.Services[other].Host; h != s.Host {
			errs = append(errs, fmt.Sprintf("services.%s: секрет %s уже у сервиса %s на хосте %s — один секрет уходит только на один хост, здесь %s", name, s.Secret, other, h, s.Host))
		}
	}
	return errs
}

// CheckPiModels accepts only models.json where every apiKey and header value is
// an environment reference ($NAME): a literal key or a !command must not travel
// into the VM, where the agent could read it.
func CheckPiModels(data []byte) error {
	var f struct {
		Providers map[string]map[string]json.RawMessage `json:"providers"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return fmt.Errorf("не JSON: %w", err)
	}
	isRef := func(v string) bool { return envRef.MatchString(v) }
	for id, p := range f.Providers {
		if raw, ok := p["baseUrl"]; ok {
			var v string
			if json.Unmarshal(raw, &v) != nil {
				return fmt.Errorf("provider %s: baseUrl не строка", id)
			}
			if reason := UnsafeBaseURL(v); reason != "" {
				return fmt.Errorf("provider %s: baseUrl %s", id, reason)
			}
		}
		if raw, ok := p["apiKey"]; ok {
			var v string
			if json.Unmarshal(raw, &v) != nil || !isRef(v) {
				return fmt.Errorf("provider %s: apiKey должен быть ссылкой на переменную ($NAME), а не значением", id)
			}
		}
		if raw, ok := p["headers"]; ok {
			var h map[string]string
			if json.Unmarshal(raw, &h) != nil {
				return fmt.Errorf("provider %s: headers не объект со строками", id)
			}
			for k, v := range h {
				if !isRef(v) {
					return fmt.Errorf("provider %s: заголовок %s должен быть ссылкой на переменную ($NAME)", id, k)
				}
			}
		}
	}
	return nil
}

// envRef is the only accepted form of a reference: $NAME and nothing else, so
// text appended after the name cannot carry a real value into the VM.
var envRef = regexp.MustCompile(`^\$[A-Za-z_][A-Za-z0-9_]*$`)

var sensitiveParam = regexp.MustCompile(`(?i)(key|token|secret|auth|pass|pwd|sig|credential)`)

// UnsafeBaseURL explains why a provider URL may carry a secret ("" if it does
// not). The URL itself is never included: it is the thing that may hold the secret.
func UnsafeBaseURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "не разбирается как URL"
	}
	if u.User != nil {
		return "содержит логин или пароль"
	}
	for _, part := range []string{u.RawQuery, u.Fragment} {
		for _, kv := range strings.FieldsFunc(part, func(r rune) bool { return r == '&' || r == ';' }) {
			name, _, _ := strings.Cut(kv, "=")
			if sensitiveParam.MatchString(name) {
				return "содержит параметр, похожий на секрет"
			}
		}
	}
	return ""
}
