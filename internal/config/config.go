// Package config loads box.yaml: services the sandbox may reach, agents, and modes.
package config

import (
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"box/internal/auth"
)

type Config struct {
	DNS          DNS                  `yaml:"dns"`
	Services     map[string]Service   `yaml:"services"`
	Agents       map[string]Agent     `yaml:"agents"`
	DefaultAgent string               `yaml:"default_agent"`
	Modes        map[string]Mode      `yaml:"modes"`
	Task         Task                 `yaml:"task"`
	Machine      Machine              `yaml:"machine"`
	Tools        map[string]Tool      `yaml:"tools"`
	MCP          map[string]MCP       `yaml:"mcp"`
	Docker       Docker               `yaml:"docker"`
	Go           Go                   `yaml:"go"`
	Toolchains   map[string]Toolchain `yaml:"toolchains"`
	Resources    Resources            `yaml:"resources"`

	// DefaultAgentFrom lists the files that set default_agent, in load order:
	// the last one wins. Empty: the built-in value. box agents default writes
	// box.d/agents.yaml, which silently beat a default_agent edited in box.yaml.
	DefaultAgentFrom []string `yaml:"-"`

	// ServiceFrom is the last file that defined or changed each service; a
	// service missing here is built in. For box --dry-run: which layer a
	// setting comes from.
	ServiceFrom map[string]string `yaml:"-"`
}

// Toolchain is a package manager other than Go (npm, pip): which services its
// registry needs, its variables where the registry is reachable and where it is
// not, and a cache directory that outlives the session.
type Toolchain struct {
	// Services must all be in the session for the toolchain to be on.
	Services []string `yaml:"services"`
	// Env is set where the toolchain is on; URLs in it must point at its services.
	// The values reach the VM as they are: no secrets here.
	Env map[string]string `yaml:"env"`
	// OffEnv is set where it is off, so that the tool fails at once instead of
	// waiting for a network that is blocked.
	OffEnv map[string]string `yaml:"off_env"`
	// Cache is a directory in the VM (under /home/agent) kept in a msb disk
	// volume between sessions; empty means no cache.
	Cache string `yaml:"cache"`
	// CacheVolumes is how many sessions at once get the cache; 0 means 2.
	CacheVolumes int `yaml:"cache_volumes"`
}

// Volumes is how many cache volumes the toolchain has, 0 without a cache.
func (t Toolchain) Volumes() int {
	switch {
	case t.Cache == "":
		return 0
	case t.CacheVolumes == 0:
		return 2
	}
	return t.CacheVolumes
}

// ToolchainsOn returns the toolchains whose services are all among names, sorted.
func (c *Config) ToolchainsOn(names []string) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(c.Toolchains)) {
		t := c.Toolchains[name]
		on := len(t.Services) > 0
		for _, s := range t.Services {
			on = on && slices.Contains(names, s)
		}
		if on {
			out = append(out, name)
		}
	}
	return out
}

// Tool is a CLI binary that box downloads on the host and mounts read-only
// into every VM (box tools add). The name is the command in the VM.
type Tool struct {
	// URL is a linux/arm64 release: a single binary or an archive with it
	// inside (see ToolArchive).
	URL string `yaml:"url"`
	// SHA256 of the download. Required: the binary runs with the mode's tokens.
	SHA256 string `yaml:"sha256"`
	// Bin is the binary's path inside the archive; empty for a plain binary.
	Bin string `yaml:"bin"`
	// Dir unpacks the whole archive into ~/.box/tools/pkg/<name>, for tools
	// that need files beside the binary; bin/<name> links to Bin there.
	Dir         bool   `yaml:"dir,omitempty"`
	Description string `yaml:"description"`
	// Services the tool talks to; only shown, the mode decides what is reachable.
	Services []string `yaml:"services"`
}

// MCP is a remote MCP server (streamable HTTP or SSE) that the agents in the
// VM register (box mcp add). To the sandbox it is an ordinary service: the URL
// is on the service's host, so its token is substituted there and nowhere else.
type MCP struct {
	Service string `yaml:"service"`
	URL     string `yaml:"url"`
	// Transport is http (streamable HTTP, the default) or sse.
	Transport string `yaml:"transport,omitempty"`
}

// MCPFormats are the agents' MCP config formats (agents.<name>.mcp_config) that
// the image hook box-mcp writes, with the transports each agent understands.
var MCPFormats = map[string][]string{
	"claude-json": {"http", "sse"}, // ~/.claude.json, mcpServers
	"codex-toml":  {"http"},        // ~/.codex/config.toml, [mcp_servers.<name>]
	"pi-json":     {"http"},        // ~/.pi/agent/mcp.json, mcpServers
}

// Go configures Go modules in the VM. Go is on in a session whose services
// include the proxy's host; elsewhere GOPROXY is off.
type Go struct {
	// Proxy is GOPROXY: one https URL, without ",direct" — direct fetches
	// cannot pass the allowlist anyway, and the error would be about them.
	Proxy string `yaml:"proxy"`
	// SumDB is GOSUMDB ("off", "name", or "name+key url").
	SumDB string `yaml:"sumdb"`
	// CacheVolumes is how many sessions at once get a persistent GOCACHE and
	// GOMODCACHE (a msb disk volume each); 0 turns the cache off.
	CacheVolumes int `yaml:"cache_volumes"`
}

// ProxyHost is the host of GOPROXY, "" if it is not set or not an https URL.
func (g Go) ProxyHost() string {
	u, err := url.Parse(g.Proxy)
	if err != nil || u.Scheme != "https" {
		return ""
	}
	return u.Hostname()
}

// SumDBHost is the host GOSUMDB talks to: the URL if given, else the name.
// It is "" when the checksum database is off.
func (g Go) SumDBHost() string {
	f := strings.Fields(g.SumDB)
	switch {
	case len(f) == 0 || f[0] == "off":
		return ""
	case len(f) > 1:
		u, err := url.Parse(f[1])
		if err != nil {
			return ""
		}
		return u.Hostname()
	}
	name, _, _ := strings.Cut(f[0], "+")
	return name
}

// GoEnabled reports whether a session with these services can fetch Go modules.
func (c *Config) GoEnabled(names []string) bool {
	host := c.Go.ProxyHost()
	if host == "" {
		return false
	}
	for _, n := range names {
		if slices.Contains(c.Services[n].Hosts(), host) {
			return true
		}
	}
	return false
}

// Docker lists the services added to sessions started with --docker (registries).
type Docker struct {
	Services []string `yaml:"services"`
}

// Machine configures long-lived machines (box machine up), the way the box-bb plugin for bb uses them.
type Machine struct {
	Image string `yaml:"image"`
	// Agents are the agents in the machine image; bb picks one per thread. Only
	// their LLMs reach the machine: an added agent's key stays out of it.
	Agents []string `yaml:"agents"`
}

// DNS configures the sandbox resolver. Corp and Public are upstream lists tried
// in order; a single address may be written as a plain string.
type DNS struct {
	Listen string `yaml:"listen"`
	Corp   Addrs  `yaml:"corp"`
	Public Addrs  `yaml:"public"`
}

// Addrs is a list of DNS upstreams that also accepts one scalar in YAML
// (`public: 77.88.8.8` and `public: [1.1.1.1, 77.88.8.8]` are both valid).
type Addrs []string

func (a *Addrs) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		*a = Addrs{n.Value}
		return nil
	case yaml.SequenceNode:
		var l []string
		if err := n.Decode(&l); err != nil {
			return err
		}
		*a = l
		return nil
	}
	return fmt.Errorf("строка %d: ожидается адрес или список адресов", n.Line)
}

// String is the form used in a CoreDNS `forward` directive.
func (a Addrs) String() string { return strings.Join(a, " ") }

// Service is an external host the sandbox may reach, optionally with a secret
// that the host-side network stack substitutes for a placeholder.
type Service struct {
	Host string `yaml:"host,omitempty"`
	// Also are more names of the same service (a download host, a CDN): they
	// get the same port and DNS group, but no token — msb substitutes the secret
	// on Host only. Names only, no masks: the allowlist and CoreDNS match names.
	Also []string `yaml:"also,omitempty"`
	// Kind turns on behaviour tied to what the service is, not to its name:
	//   gitlab — glab and box task in the VM point at this host; it is a git host (Git) always.
	//   its env must be GitLabEnv.
	//   jira   — box task --jira reads the issue from this host.
	Kind string `yaml:"kind,omitempty"`
	// Git makes git in the VM authorize on this host: the credential helper and
	// ~/.netrc hand out the placeholder, SSH addresses are rewritten to HTTPS, and
	// Go fetches its private modules past the proxy (GoPrivate). Any forge: a second
	// GitLab, GitHub, Gitea, Bitbucket Server.
	Git bool `yaml:"git,omitempty"`
	// GitUser is the login git sends with the token (Basic): oauth2 for GitLab,
	// x-access-token for GitHub. Empty means oauth2.
	GitUser string `yaml:"git_user,omitempty"`
	// GoPrivate are GOPRIVATE patterns for the git host's modules, e.g.
	// [github.com/acme/*]. Empty means the whole host, except public forges
	// (see GoPrivatePatterns).
	GoPrivate []string `yaml:"go_private,omitempty"`
	// Port is the TCP port the sandbox may reach; 0 means 443. A token is
	// substituted only on 443: TLS interception works on that port alone.
	Port       int      `yaml:"port,omitempty"`
	DNS        string   `yaml:"dns,omitempty"` // corp | public
	Secret     string   `yaml:"secret,omitempty"`
	Env        string   `yaml:"env,omitempty"`
	Headers    []string `yaml:"headers,omitempty"`
	UpstreamCA string   `yaml:"upstream_ca,omitempty"`
	Rotate     string   `yaml:"rotate,omitempty"`
	// AgentUser is the GitLab username the rotate: gitlab-pat token must belong
	// to. Empty means any agent-* account (ADR-002: agent-<login>).
	AgentUser string `yaml:"agent_user,omitempty"`
	// StripPrefix is cut from the secret before it is handed to msb; Expose then
	// builds the agent's variable as prefix + placeholder (pi requires tokens
	// that look like "sk-ant-oat01-…"; msb substitutes inside the string).
	StripPrefix string `yaml:"strip_prefix,omitempty"`
	// Expose sets extra VM variables; "{placeholder}" becomes the secret's placeholder.
	Expose map[string]string `yaml:"expose,omitempty"`
	// Description says what the service is. It is shown to the agent in the VM
	// (see BOX_SERVICES) and in `box service list`.
	Description string `yaml:"description,omitempty"`
	// Scheme is the word before the token in the first header, e.g. "Bearer".
	// It only shapes the example given to the agent; the substitution is the same.
	// Empty means "Bearer" for Authorization and none for other headers.
	Scheme string `yaml:"scheme,omitempty"`
	// Modes lists the modes (ask, box, task, bb) in which the service is available,
	// in addition to the services listed under modes.<name>.services.
	Modes []string `yaml:"modes,omitempty"`
	// Auth names a login scheme of internal/auth for secrets that the Keychain
	// alone cannot hold: chatgpt-oauth (refreshed on the host), command (printed
	// by TokenCommand). Empty: the Keychain value is used as is.
	Auth string `yaml:"auth,omitempty"`
	// TokenCommand is the argv of auth: command, run on the host without a shell
	// at every session start; its one line of output is the token. The config is
	// only read from ~/.config/box, so this is the user's own command.
	TokenCommand []string `yaml:"token_command,omitempty"`
	// User is the login of Basic auth. It is not secret: the VM gets it in
	// <env>_USER and the agent builds "Basic base64(user:$ENV)"; msb substitutes
	// the placeholder inside Basic too.
	User string `yaml:"user,omitempty"`
	// TokenPattern finds the token in what box login reads: tools that print a
	// whole screen around it (claude setup-token) can be piped in.
	TokenPattern string `yaml:"token_pattern,omitempty"`
	// LoginHint is shown by box login: where the token comes from.
	LoginHint string `yaml:"login_hint,omitempty"`
	// TokenURL is the page where the token is made; box setup and box login
	// show it next to login_hint.
	TokenURL string `yaml:"token_url,omitempty"`
	// Verify is the path of a GET request on Host that answers 200 to a valid
	// token, e.g. /rest/api/2/myself: box login tries the token before storing
	// it. A GitLab with rotate: gitlab-pat is checked anyway (its account).
	Verify string `yaml:"verify,omitempty"`
	// LoginCommand is the argv box setup runs on this machine, in the terminal,
	// to get the login: with token_pattern the token is taken from its output
	// (claude setup-token), with auth the scheme imports what it left on disk
	// (codex login). Without a shell, like token_command.
	LoginCommand []string `yaml:"login_command,omitempty"`
	// Allow and Deny are rules by method and path ("POST /api/v4/user/*"),
	// checked by box's proxy on the host (internal/policy): msb itself filters
	// by host and port only. Allow, when set, lists all that may pass; deny wins.
	Allow []string `yaml:"allow,omitempty"`
	Deny  []string `yaml:"deny,omitempty"`
}

// HasRules reports whether the service has allow or deny rules.
func (s Service) HasRules() bool { return len(s.Allow) > 0 || len(s.Deny) > 0 }

// TCPPort is the port of the service in the sandbox allowlist.
func (s Service) TCPPort() int {
	if s.Port == 0 {
		return 443
	}
	return s.Port
}

// GitLabEnv is the variable of the kind gitlab service. The image hard-codes it
// (images/base: git-credential-box, gitlab-https.sh) and glab reads it itself.
const GitLabEnv = "GITLAB_TOKEN"

// Hosts are all names of the service in the allowlist and DNS: Host, then Also.
func (s Service) Hosts() []string { return append([]string{s.Host}, s.Also...) }

// Placeholder is the string msb puts in the VM instead of the secret in env.
func (s Service) Placeholder() string { return "$MSB_" + s.Env }

// GitHost reports whether git in the VM authorizes on the service's host.
func (s Service) GitHost() bool { return s.Git || s.Kind == "gitlab" }

// publicForges host public modules too: the whole host in GOPRIVATE would take
// them past the proxy and the checksum database.
var publicForges = []string{"github.com", "gitlab.com", "bitbucket.org", "codeberg.org"}

// GoPrivatePatterns are the service's GOPRIVATE entries: go_private if set,
// else the host of a git service, except a public forge, which gets none.
func (s Service) GoPrivatePatterns() []string {
	switch {
	case len(s.GoPrivate) > 0:
		return s.GoPrivate
	case !s.GitHost() || slices.Contains(publicForges, s.Host):
		return nil
	}
	return []string{s.Host}
}

// GitLogin is the user name git sends with the placeholder.
func (s Service) GitLogin() string {
	if s.GitUser == "" {
		return "oauth2"
	}
	return s.GitUser
}

// UserEnv is the VM variable with the Basic auth login, "" without a login.
func (s Service) UserEnv() string {
	if s.User == "" || s.Env == "" {
		return ""
	}
	return s.Env + "_USER"
}

// InKeychain reports whether the service's token is a Keychain entry that
// box login fills. A scheme that gets it elsewhere (auth: command) keeps
// nothing there: such a service is ready without a login.
func (s Service) InKeychain() bool {
	if s.Secret == "" {
		return false
	}
	if s.Auth == "" {
		return true
	}
	d, err := auth.Get(s.Auth)
	return err != nil || !d.Keyless
}

type Agent struct {
	// Description says what the agent is and which subscription it needs; it
	// helps to pick an agent on the first run and in box agents.
	Description string   `yaml:"description"`
	Image       string   `yaml:"image"`
	Command     []string `yaml:"command"`
	// TaskCommand runs the agent non-interactively in task mode; "{prompt}" is replaced with the task.
	TaskCommand []string `yaml:"task_command"`
	LLM         string   `yaml:"llm"`
	// Build is where the image comes from: a directory of the images built into
	// box (claude) or a host directory with a Dockerfile FROM box-base.
	Build string `yaml:"build"`
	// Providers are extra LLM services of this agent only (pi's own model
	// providers). They are reachable in every mode. Each secret is optional,
	// LLM's too: the agent needs a login for any one of them.
	Providers []string `yaml:"providers"`
	// Instructions are the agent's instruction files in the VM (~/...). The
	// image hook adds the list of services and tools to them.
	Instructions []string `yaml:"instructions"`
	// Files are the agent's config files in the VM: path in the VM (~/...) → file.
	Files map[string]File `yaml:"files"`
	// State are the agent's directories in the VM (~/...) that outlive the VM:
	// session history for --resume. They live in a msb volume per project and
	// agent (see sandbox.AcquireState); empty means every session starts clean.
	State []string `yaml:"state"`
	// Env holds plain VM variables of the agent: endpoints, model, flags. The
	// values reach the VM as is, so no secret goes here: secrets are services.
	Env map[string]string `yaml:"env"`
	// MCPConfig is the format of the agent's MCP config (a key of MCPFormats)
	// in which the image hook registers the remote MCP servers; "none" or empty:
	// the agent does not get them.
	MCPConfig string `yaml:"mcp_config"`
}

// LLMs are the agent's model services: its LLM and its own providers.
func (a Agent) LLMs() []string { return append([]string{a.LLM}, a.Providers...) }

// Requires reports whether a session cannot start without the service's
// secret: the agent's LLM, unless the agent has providers, when a login for any
// of its LLMs will do (pi on company models without a Claude subscription).
func (a Agent) Requires(service string) bool { return service == a.LLM && len(a.Providers) == 0 }

// File is a config file handed to the agent. It may hold no real secret: the
// VM gets it as a plain variable.
type File struct {
	// From is the file on the host, under ~/.config/box.
	From string `yaml:"from"`
	// Check is a format with a stricter check: pi-models (keys only as $NAME).
	Check string `yaml:"check"`
}

type Task struct {
	// ForkNamespace is where task mode forks projects (e.g. the agent's user or a subgroup).
	ForkNamespace string `yaml:"fork_namespace"`
	// PushToProject lets task mode push branches to the project itself when
	// ForkNamespace is empty. That needs the Developer role for the agent account.
	PushToProject bool `yaml:"push_to_project"`
	// NotifyWebhook is an incoming webhook (Mattermost, Slack) that hears when a
	// background task ends. It is called from the host and gets only the repo,
	// the outcome and the MR link, never the task text.
	NotifyWebhook string `yaml:"notify_webhook"`
}

// CheckTarget refuses task mode without a fork. The agent account is a Reporter
// in the project (ADR-002): it cannot push there, and with the Developer role
// the pipeline of the agent's MR would run in the project with its dev secrets.
func (t Task) CheckTarget() error {
	if t.ForkNamespace != "" || t.PushToProject {
		return nil
	}
	return ErrTaskTarget
}

var ErrTaskTarget = errors.New(`task: не задан task.fork_namespace — куда пушить ветку агента.
  Учётка агента в проекте — Reporter: пушить в него она не может, ветка идёт в форк, MR — из форка.
  С ролью Developer пайплайн MR агента шёл бы в самом проекте, с доступом к dev-секретам Vault.
  Пропишите в ~/.config/box/box.yaml:
    task:
      fork_namespace: <пространство для форков: подгруппа или учётка агента>
  Push в сам проект (учётка агента — Developer, риск принят): task.push_to_project: true`)

type Mode struct {
	Mount       string   `yaml:"mount"` // ro | rw | none
	Services    []string `yaml:"services"`
	OnViolation string   `yaml:"on_violation"`
	// ServicesFrom adds the services of another mode, its own list and those
	// that name it in their modes: box ask "вопрос" reaches what box reaches.
	ServicesFrom string `yaml:"services_from,omitempty"`
	// ReadOnly lets only GET and HEAD reach the services, except the agents'
	// LLMs, through box's rules proxy. Services on a port other than 443 are
	// left out: the proxy sees requests on 443 only.
	ReadOnly bool `yaml:"read_only,omitempty"`
}

type Resources struct {
	CPUs       int    `yaml:"cpus"`
	Memory     string `yaml:"memory"`
	DockerDisk string `yaml:"docker_disk"`
}

// PiModelsPath is where pi reads its model providers in the VM.
const PiModelsPath = "~/.pi/agent/models.json"

// PiSettingsPath is pi's settings in the VM: box pi import puts the model choice
// there on top of the image's settings.
const PiSettingsPath = "~/.pi/agent/settings.json"

// AgentServices returns the services a session needs: the mode's plus the agent's LLM.
func (c *Config) AgentServices(mode, agent string) ([]string, error) {
	m, ok := c.Modes[mode]
	if !ok {
		return nil, fmt.Errorf("нет режима %q", mode)
	}
	a, ok := c.Agents[agent]
	if !ok {
		return nil, fmt.Errorf("нет агента %q", agent)
	}
	names := append(append(a.LLMs(), m.Services...), c.servicesOfMode(mode)...)
	if m.ServicesFrom != "" {
		// Package registries stay with their own mode: installing a package runs
		// its scripts, and a question is no reason to run someone else's code.
		inherited := append(slices.Clone(c.Modes[m.ServicesFrom].Services), c.servicesOfMode(m.ServicesFrom)...)
		names = append(names, slices.DeleteFunc(inherited, c.toolchainService)...)
	}
	if m.ReadOnly {
		llm := c.LLMServices()
		names = slices.DeleteFunc(names, func(n string) bool { return !llm[n] && c.Services[n].TCPPort() != 443 })
	}
	return dedup(names), nil
}

// toolchainService reports whether a package manager (toolchains) uses the service.
func (c *Config) toolchainService(name string) bool {
	for _, t := range c.Toolchains {
		if slices.Contains(t.Services, name) {
			return true
		}
	}
	return false
}

// LLMServices are the agents' own LLM endpoints and providers: the agent
// already uses them, so they are not listed to it as services to call.
func (c *Config) LLMServices() map[string]bool {
	h := map[string]bool{}
	for _, a := range c.Agents {
		for _, s := range a.LLMs() {
			h[s] = true
		}
	}
	return h
}

// MachineServices returns the services of a bb machine: the bb mode's plus the
// LLM of every agent in the machine image, since bb picks the agent per thread.
func (c *Config) MachineServices() ([]string, error) {
	m, ok := c.Modes["machine"]
	if !ok {
		return nil, errors.New("нет режима machine")
	}
	var names []string
	for _, name := range c.Machine.Agents {
		a := c.Agents[name]
		names = append(names, a.LLMs()...)
	}
	names = append(append(names, m.Services...), c.servicesOfMode("machine")...)
	return dedup(names), nil
}

// ServicesOfKind returns the names of services of the given kind, sorted.
func (c *Config) ServicesOfKind(kind string) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		if c.Services[name].Kind == kind {
			out = append(out, name)
		}
	}
	return out
}

// servicesOfMode returns the services that declare the mode in their own modes list.
func (c *Config) servicesOfMode(mode string) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(c.Services)) {
		if slices.Contains(c.Services[name].Modes, mode) {
			out = append(out, name)
		}
	}
	return out
}

// AuthExample is how an agent sends the token to the service: the first header
// with the placeholder variable, e.g. "Authorization: Bearer $JIRA_TOKEN", or
// with a login "Authorization: Basic base64(robot:$NEXUS_TOKEN)".
func (s Service) AuthExample() string {
	header, scheme := s.AuthHeader()
	if header == "" {
		return ""
	}
	if s.User != "" {
		return header + ": Basic base64(" + s.User + ":$" + s.Env + ")"
	}
	if scheme != "" {
		scheme += " "
	}
	return header + ": " + scheme + "$" + s.Env
}

// AuthHeader is the header the token goes in and the word before it ("Bearer"
// by default for Authorization); "" if the service has no token header.
func (s Service) AuthHeader() (header, scheme string) {
	if len(s.Headers) == 0 || s.Env == "" {
		return "", ""
	}
	header, scheme = s.Headers[0], s.Scheme
	if scheme == "" && strings.EqualFold(header, "Authorization") {
		scheme = "Bearer"
	}
	return header, scheme
}

// AgentFiles reads the config files of the given agents: path in the VM →
// content. A file with a format check must pass it: the content goes to the VM
// as a plain variable. The caller also checks it for the session's secrets.
func (c *Config) AgentFiles(agents ...string) (map[string]string, error) {
	out := map[string]string{}
	for _, name := range agents {
		for _, vm := range slices.Sorted(maps.Keys(c.Agents[name].Files)) {
			f := c.Agents[name].Files[vm]
			data, err := os.ReadFile(f.From)
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("agents.%s.files: нет файла %s", name, f.From)
			}
			if err != nil {
				return nil, err
			}
			if f.Check == "pi-models" {
				if err := CheckPiModels(data); err != nil {
					return nil, fmt.Errorf("%s: %w", f.From, err)
				}
			}
			out[vm] = string(data)
		}
	}
	return out, nil
}

// DNSNames returns allowed host names grouped by upstream: corp and public.
func (c *Config) DNSNames() (corp, public []string) {
	for _, s := range c.Services {
		if s.DNS == "corp" {
			corp = append(corp, s.Hosts()...)
		} else {
			public = append(public, s.Hosts()...)
		}
	}
	sort.Strings(corp)
	sort.Strings(public)
	return dedup(corp), dedup(public)
}

func dedup(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// ExpandHome turns a leading ~/ into the home directory.
func ExpandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, p[2:])
	}
	return p
}
