package main

import (
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"box/internal/config"
)

const mcpUsage = `box mcp — удалённые MCP-серверы для агентов в песочнице

  box mcp                         серверы: url, транспорт, сервис и его режимы
  box mcp add <имя> --service S --url https://<хост сервиса>/… [--transport http|sse]
                                  подключить сервер; токен — сервиса S (box service add, box login)
  box mcp rm <имя>                убрать сервер, подключённый через add

Для песочницы MCP-сервер — обычный сервис: хост url должен быть хостом сервиса, токен
подставляется только туда. Сервер есть в сессии, только если в ней есть его сервис.
Регистрирует его хук образа в конфиге агента (agents.<имя>.mcp_config); SSE понимает
только Claude Code. Уже идущие сессии и машины изменений не видят.
`

var mcpCommands = []command{
	{run: noArgs(mcpList)},
	{name: "list", run: noArgs(mcpList)},
	{name: "add", run: mcpAdd},
	{name: "rm", run: oneName("box mcp rm <имя>", mcpRemove)},
}

// mcpFile keeps the servers of box mcp add.
func mcpFile() string { return filepath.Join(config.Dir(), "box.d", "mcp.yaml") }

type userMCP struct {
	MCP map[string]config.MCP `yaml:"mcp"`
}

// updateMCP applies change to the MCP file under the config lock; the whole
// config is checked before the file is written (the URL's host against its
// service's, among others). The file may be edited by hand: entries change in
// place, comments and the rest stay (updateBoxd).
func updateMCP(change func(*userMCP) error) (*config.Config, error) {
	return updateBoxd(mcpFile(), "# MCP-серверы из box mcp add. Можно править руками: формат тот же, что mcp: в box.yaml.\n", change)
}

func mcpAdd(args []string) error {
	fs := flag.NewFlagSet("mcp add", flag.ContinueOnError)
	var m config.MCP
	fs.StringVar(&m.Service, "service", "", "сервис, на хосте которого сервер (box service list)")
	fs.StringVar(&m.URL, "url", "", "адрес сервера, https://<хост сервиса>/…")
	fs.StringVar(&m.Transport, "transport", "http", "http (streamable HTTP) или sse")
	name, err := nameAndFlags(fs, args, "box mcp add <имя> --service S --url https://…")
	if err != nil {
		return err
	}
	if !config.MCPName.MatchString(name) {
		return fmt.Errorf("имя сервера: строчные латинские буквы, цифры, _ и -, начинается с буквы: %q", name)
	}
	if m.Service == "" || m.URL == "" {
		return errors.New("нужны --service и --url")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	exists := fmt.Errorf("MCP %q уже есть; заменить: box mcp rm %s и снова add", name, name)
	// From box.yaml or another file; one in mcp.yaml is checked again under the
	// lock, where a second box mcp add at the same time can be seen.
	if _, ok := cfg.MCP[name]; ok {
		return exists
	}
	if _, ok := cfg.Services[m.Service]; !ok {
		return fmt.Errorf("--service: нет сервиса %q. Заведите его: box service add %s --host … --description …", m.Service, m.Service)
	}
	if cfg, err = updateMCP(func(u *userMCP) error {
		if _, ok := u.MCP[name]; ok {
			return exists
		}
		u.MCP[name] = m
		return nil
	}); err != nil {
		return err
	}
	svc := cfg.Services[m.Service]
	fmt.Fprintf(os.Stderr, "box: MCP %s добавлен (%s)\n", name, mcpFile())
	fmt.Fprintf(os.Stderr, "  %s (%s), сервис %s, режимы: %s\n", m.URL, m.Transport, m.Service, dash(strings.Join(modesOf(cfg, m.Service), ", ")))
	if svc.Secret != "" {
		fmt.Fprintf(os.Stderr, "  токен — сервиса %s: без него сервер в сессию не попадёт (box login %s)\n", m.Service, svc.Secret)
	}
	fmt.Fprintf(os.Stderr, "  регистрируется у агентов: %s\n", dash(strings.Join(mcpAgents(cfg, m.Transport), ", ")))
	fmt.Fprintln(os.Stderr, runningNote)
	return nil
}

// mcpAgents are the agents that register a server with this transport.
func mcpAgents(cfg *config.Config, transport string) []string {
	var out []string
	for _, name := range sortedAgentNames(cfg) {
		for _, t := range config.MCPFormats[cfg.Agents[name].MCPConfig] {
			if t == transport {
				out = append(out, name)
			}
		}
	}
	return out
}

func mcpRemove(name string) error {
	if _, err := updateMCP(func(u *userMCP) error {
		if _, ok := u.MCP[name]; !ok {
			return fmt.Errorf("MCP %q подключён не через box mcp add (из box.yaml убирайте в конфиге)", name)
		}
		delete(u.MCP, name)
		return nil
	}); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "box: MCP %s убран\n", name)
	fmt.Fprintln(os.Stderr, runningNote)
	return nil
}

func mcpList() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(cfg.MCP) == 0 {
		fmt.Println("MCP-серверов нет: box mcp add <имя> --service S --url https://… (box mcp help)")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "MCP\tURL\tТРАНСПОРТ\tСЕРВИС\tРЕЖИМЫ\tАГЕНТЫ")
	for _, name := range slices.Sorted(maps.Keys(cfg.MCP)) {
		m := cfg.MCP[name]
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", name, m.URL, m.Transport, m.Service,
			dash(strings.Join(modesOf(cfg, m.Service), ",")), dash(strings.Join(mcpAgents(cfg, m.Transport), ",")))
	}
	return tw.Flush()
}
