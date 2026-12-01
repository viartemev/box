package sandbox

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"box/internal/config"
)

// AgentService describes, for the agent inside the VM, one service whose token
// is available there. It holds no secret: Env is a variable with a placeholder.
// The image hook box-services turns the list into text the agents read.
type AgentService struct {
	Name string `json:"name"`
	Host string `json:"host"`
	Env  string `json:"env"`
	// User is the Basic auth login (not secret), also in the variable UserEnv.
	User        string `json:"user,omitempty"`
	UserEnv     string `json:"user_env,omitempty"`
	Description string `json:"description,omitempty"`
	Use         string `json:"use,omitempty"`
}

// agentEnv hands the agents what the config says about them: their own plain
// variables (agents.<name>.env) and, for the image hooks to apply, their
// instruction files (BOX_INSTRUCTIONS, see box-services), their config files
// (BOX_FILES, see box-files), their personal layers (see homeLayerArgs) and the
// tools mount. secretEnv holds the session's real values ("VAR=value"): a
// variable or a file that contains one of them is refused, since both reach the
// VM as is.
func agentEnv(cfg *config.Config, agents []string, secretEnv []string) ([]string, error) {
	hasSecret := func(s string) bool { return containsSecret(s, secretEnv) }
	var args []string
	// The config allows one value per variable among the agents of a bb machine.
	seen := map[string]bool{}
	for _, name := range agents {
		env := cfg.Agents[name].Env
		for _, k := range slices.Sorted(maps.Keys(env)) {
			if hasSecret(env[k]) {
				return nil, fmt.Errorf("agents.%s.env.%s: настоящий секрет — в VM переменные агента попадают как есть; секреты передаются через сервис (box service add)", name, k)
			}
			if !seen[k] {
				seen[k] = true
				args = append(args, "-e", k+"="+env[k])
			}
		}
	}
	var instructions []string
	for _, name := range agents {
		instructions = append(instructions, cfg.Agents[name].Instructions...)
	}
	if len(instructions) > 0 {
		args = append(args, "-e", "BOX_INSTRUCTIONS="+strings.Join(dedupStrings(instructions), ":"))
	}
	files, err := cfg.AgentFiles(agents...)
	if err != nil {
		return nil, err
	}
	if len(files) > 0 {
		for vm, content := range files {
			if hasSecret(content) {
				return nil, fmt.Errorf("в файле для %s настоящий секрет: в VM файлы попадают как есть", vm)
			}
		}
		data, err := json.Marshal(files)
		if err != nil {
			return nil, err
		}
		args = append(args, "-e", "BOX_FILES="+string(data))
	}
	layers, err := homeLayerArgs(cfg, agents, secretEnv)
	if err != nil {
		return nil, err
	}
	args = append(args, layers...)
	tools, err := toolArgs(cfg)
	if err != nil {
		return nil, err
	}
	return append(args, tools...), nil
}

// GuestTools is where the tools directory is mounted; images have its bin in PATH.
const GuestTools = "/opt/box/tools"

// ToolsDir holds the tools that box tools add downloaded: bin/<name>, and
// pkg/<name> for a tool unpacked whole (bin/<name> is a relative link there).
func ToolsDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".box", "tools")
}

// AgentTool describes an installed tool to the agent (image hook box-services).
type AgentTool struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Services    []string `json:"services,omitempty"`
}

// toolArgs mounts the tools read-only: only box on the host writes there, and
// a binary the agent could replace would run with the tokens of the next session.
func toolArgs(cfg *config.Config) ([]string, error) {
	bin := filepath.Join(ToolsDir(), "bin")
	entries, err := os.ReadDir(bin)
	if err != nil || len(entries) == 0 {
		return nil, nil
	}
	args, err := volume(ToolsDir(), GuestTools, "ro")
	if err != nil {
		return nil, err
	}
	var listed []AgentTool
	for _, e := range entries {
		if t, ok := cfg.Tools[e.Name()]; ok {
			listed = append(listed, AgentTool{Name: e.Name(), Description: t.Description, Services: t.Services})
		}
	}
	if len(listed) > 0 {
		data, err := json.Marshal(listed)
		if err != nil {
			return nil, err
		}
		args = append(args, "-e", "BOX_TOOLS="+string(data))
	}
	return args, nil
}

// AgentMCP describes one remote MCP server for the image hook box-mcp, which
// registers it in the agents' configs. It holds no secret: the header refers to
// Env, the variable with the service's placeholder.
type AgentMCP struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	Transport   string `json:"transport"`
	Service     string `json:"service"`
	Description string `json:"description,omitempty"`
	Header      string `json:"header,omitempty"`
	Scheme      string `json:"scheme,omitempty"`
	Env         string `json:"env,omitempty"`
}

// mcpEnv hands the hook the MCP servers of the session (BOX_MCP) and the config
// formats of its agents (BOX_MCP_CONFIG). A server is in the session only with
// its service, and, if the service has a token, only when the token is there:
// like the service list, the agent should not get a server that rejects it.
// secretEnv holds the session's real values ("VAR=value").
func mcpEnv(cfg *config.Config, agents, names, secretEnv []string) ([]string, error) {
	var formats, transports []string
	for _, a := range agents {
		f := cfg.Agents[a].MCPConfig
		if t, ok := config.MCPFormats[f]; ok {
			formats = append(formats, f)
			transports = append(transports, t...)
		}
	}
	if len(formats) == 0 || len(cfg.MCP) == 0 {
		return nil, nil
	}
	tokens := map[string]bool{}
	for _, kv := range secretEnv {
		k, _, _ := strings.Cut(kv, "=")
		tokens[k] = true
	}
	var list []AgentMCP
	for _, name := range slices.Sorted(maps.Keys(cfg.MCP)) {
		m := cfg.MCP[name]
		svc := cfg.Services[m.Service]
		if !slices.Contains(names, m.Service) || (svc.Secret != "" && !tokens[svc.Env]) {
			continue
		}
		if !slices.Contains(transports, m.Transport) {
			fmt.Fprintf(os.Stderr, "box: MCP %s не подключён: агент не понимает транспорт %s\n", name, m.Transport)
			continue
		}
		e := AgentMCP{Name: name, URL: m.URL, Transport: m.Transport, Service: m.Service, Description: svc.Description}
		if svc.Secret != "" {
			e.Header, e.Scheme = svc.AuthHeader()
			e.Env = svc.Env
		}
		list = append(list, e)
	}
	if len(list) == 0 {
		return nil, nil
	}
	data, err := json.Marshal(list)
	if err != nil {
		return nil, err
	}
	return []string{"-e", "BOX_MCP=" + string(data), "-e", "BOX_MCP_CONFIG=" + strings.Join(dedupStrings(formats), ",")}, nil
}

func dedupStrings(in []string) []string {
	var out []string
	for _, s := range in {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// GitHost tells git in the VM how to authorize on one host. It holds no
// secret: Env names the variable with the placeholder, User is the Basic login.
// The image's credential helper and hook git-https read the list (BOX_GIT_HOSTS).
type GitHost struct {
	Host string `json:"host"`
	Env  string `json:"env"`
	User string `json:"user"`
}

// gitHosts are the session's services that git authorizes on, one per host.
func gitHosts(cfg *config.Config, names []string) []GitHost {
	var out []GitHost
	for _, name := range names {
		svc := cfg.Services[name]
		if !svc.GitHost() || slices.ContainsFunc(out, func(h GitHost) bool { return h.Host == svc.Host }) {
			continue
		}
		out = append(out, GitHost{Host: svc.Host, Env: svc.Env, User: svc.GitLogin()})
	}
	return out
}

// gitEnv points git at the session's git hosts and glab at the service of kind
// gitlab (the config allows one). BOX_GITLAB_HOST also keeps an image built
// before BOX_GIT_HOSTS working with GitLab.
func gitEnv(cfg *config.Config, names []string) ([]string, error) {
	var out []string
	if hosts := gitHosts(cfg, names); len(hosts) > 0 {
		data, err := json.Marshal(hosts)
		if err != nil {
			return nil, err
		}
		out = append(out, "-e", "BOX_GIT_HOSTS="+string(data))
	}
	for _, name := range cfg.ServicesOfKind("gitlab") {
		if slices.Contains(names, name) {
			host := cfg.Services[name].Host
			out = append(out, "-e", "BOX_GITLAB_HOST="+host, "-e", "GITLAB_HOST="+host)
			break
		}
	}
	return out, nil
}

// Go build cache in the VM: a msb disk volume (ext4), not a host folder — in a
// host folder the warm build is twice as slow (ADR-002, spike; re-measured on gopls).
const (
	GoCacheDir = "/var/cache/go"
	cacheSize  = "20G" // sparse: takes only what is written; also the toolchains' volumes
)

// ToolchainCacheDir holds the toolchains' cache volumes, one directory each.
// msb 0.7.14 refuses a disk volume at a path with a dot ("invalid or reserved
// device id"), so ~/.npm cannot be the mount point: box-entry bind-mounts the
// volume there (BOX_TOOLCHAIN_CACHES).
const ToolchainCacheDir = "/var/cache/box"

// toolchainEnv sets each toolchain's variables where its services are in the
// session and its off variables elsewhere, mounts the cache volumes it is
// given, and tells the agent which registries it has (BOX_TOOLCHAINS).
func toolchainEnv(cfg *config.Config, names []string, caches map[string]string) []string {
	var out, on, binds []string
	if cfg.GoEnabled(names) {
		on = append(on, "go")
	}
	enabled := cfg.ToolchainsOn(names)
	for _, name := range slices.Sorted(maps.Keys(cfg.Toolchains)) {
		t := cfg.Toolchains[name]
		env := t.OffEnv
		if slices.Contains(enabled, name) {
			env = t.Env
			on = append(on, name)
			if vol := caches[name]; vol != "" && t.Cache != "" {
				dir := ToolchainCacheDir + "/" + name
				out = append(out, "--mount-named", fmt.Sprintf("%s:%s:kind=disk,size=%s", vol, dir, cacheSize))
				binds = append(binds, dir+"="+t.Cache)
			}
		}
		for _, k := range slices.Sorted(maps.Keys(env)) {
			out = append(out, "-e", k+"="+env[k])
		}
	}
	if len(binds) > 0 {
		out = append(out, "-e", "BOX_TOOLCHAIN_CACHES="+strings.Join(binds, ":"))
	}
	// Set even when empty: the hook then says that no registry is reachable.
	return append(out, "-e", "BOX_TOOLCHAINS="+strings.Join(on, ","))
}

// goEnv points Go at the module proxy of the session, or turns modules off
// where the proxy is not reachable. Modules from the git hosts bypass the proxy
// and the checksum database: they are private and go through git with the placeholder.
func goEnv(cfg *config.Config, names []string, cache string) []string {
	if !cfg.GoEnabled(names) {
		return []string{"-e", "GOPROXY=off"}
	}
	sumdb := cfg.Go.SumDB
	if sumdb == "" {
		sumdb = "off"
	}
	out := []string{"-e", "GOPROXY=" + cfg.Go.Proxy, "-e", "GOSUMDB=" + sumdb}
	// The proxy cannot see private projects, and must not learn their paths.
	// Public forges are left to the proxy unless go_private names the private paths.
	var private []string
	for _, name := range names {
		private = append(private, cfg.Services[name].GoPrivatePatterns()...)
	}
	if private = dedupStrings(private); len(private) > 0 {
		out = append(out, "-e", "GOPRIVATE="+strings.Join(private, ","))
	}
	if cache != "" {
		out = append(out,
			"--mount-named", fmt.Sprintf("%s:%s:kind=disk,size=%s", cache, GoCacheDir, cacheSize),
			"-e", "BOX_GO_CACHE="+GoCacheDir,
			"-e", "GOCACHE="+GoCacheDir+"/build",
			"-e", "GOMODCACHE="+GoCacheDir+"/mod")
	}
	return out
}
