package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"box/images"
	"box/internal/config"
	"box/internal/keychain"
)

const piUsage = `box pi — модели pi в песочнице

  box pi import [--models ~/.pi/agent/models.json] [--store-keys]
      переносит провайдеров из models.json хоста, чтобы pi в VM ходил к тем же моделям:
        ~/.config/box/pi-models.json        models.json для VM: ключей нет, apiKey — ссылка на переменную
        ~/.config/box/pi-settings.json      модель по умолчанию и список Ctrl+P (первый раз — из settings.json хоста)
        ~/.config/box/pi-<провайдер>-ca.pem корпоративный CA провайдера, если публичные CA его не подтверждают
        ~/.config/box/box.d/pi-providers.yaml   сервисы (allowlist хоста, DNS, секрет, заголовок), providers и files агента pi
      ключи из models.json кладутся в Keychain только с --store-keys; иначе: box login pi-<провайдер>
      box setup делает то же и спрашивает про ключи и модель
  box pi model [<провайдер>/<модель> | claude]
      модель, с которой pi начинает в VM; без аргумента — список моделей с ключами, в терминале — выбор
`

var piCommands = []command{
	{name: "import", run: piImport},
	{name: "model", run: piModel},
}

// piProvider is one provider of the host's models.json as box will configure it.
type piProvider struct {
	ID      string // provider id in models.json
	Service string // box service and Keychain secret: pi-<id>
	Env     string // variable that holds the placeholder in the VM
	Host    string
	Headers []string
	Net     piNet
	HasKey  bool   // the provider authenticates with a key
	Key     string // literal key from the host file (never printed or written to files)
	KeyFile string // `!cat <file>` in models.json: file with the key, read only for --store-keys
}

// piNet is how the sandbox reaches a provider's host.
type piNet struct {
	DNS string // public | corp: the resolver that knows the name
	CA  []byte // the chain's CA certificates when the public roots do not verify it
}

type piImportResult struct {
	Models    []byte            // sanitized models.json
	YAML      []byte            // box.d/pi-providers.yaml
	CAs       map[string][]byte // file in the config dir → corporate CA of a provider
	Providers []piProvider
	Warnings  []string
}

var nonAlnum = regexp.MustCompile(`[^A-Za-z0-9]+`)

func piEnvName(id string) string {
	return "BOX_PI_" + strings.ToUpper(strings.Trim(nonAlnum.ReplaceAllString(id, "_"), "_")) + "_KEY"
}

func piHeaders(api string) []string {
	switch api {
	case "anthropic-messages":
		return []string{"x-api-key", "Authorization"}
	case "google-generative-ai":
		return []string{"x-goog-api-key", "Authorization"}
	}
	return []string{"Authorization"}
}

// catFile returns the file of a plain `!cat <file>` apiKey (no shell syntax), else "".
func catFile(cmd string) string {
	f := strings.Fields(strings.TrimPrefix(cmd, "!"))
	if len(f) != 2 || f[0] != "cat" || strings.ContainsAny(f[1], "$`;&|<>()\\\"'*?") {
		return ""
	}
	if strings.HasPrefix(f[1], "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, f[1][2:])
	}
	return f[1]
}

func publicHost(host string) bool {
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".local") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return false // direct IPs are not in the allowlist model
	}
	return true
}

// probePiHost finds out on this computer how the sandbox reaches host: which
// DNS knows the name, and whether its certificate needs a CA that the public
// roots lack. A corporate provider (llm.corp.example.ru) needs both, or pi in
// the VM gets neither an address nor a TLS connection. Tests replace it.
var probePiHost = func(cfg *config.Config, host string) (piNet, error) {
	n := piNet{DNS: "public"}
	found, err := resolvable(host, cfg.DNS.Public)
	if err != nil {
		return n, err
	}
	if !found {
		if len(cfg.DNS.Corp) == 0 {
			return n, errors.New("имя не находят публичные DNS, а корпоративного DNS в конфиге нет (dns.corp, профиль компании: box setup)")
		}
		if found, err = resolvable(host, cfg.DNS.Corp); err != nil {
			return n, err
		}
		if !found {
			return n, errors.New("имя не находят ни публичные DNS, ни корпоративный")
		}
		n.DNS = "corp"
	}
	if n.CA, err = privateCA(host); err != nil {
		return n, fmt.Errorf("TLS: %w", err)
	}
	return n, nil
}

// resolvable asks the DNS servers for host in turn: true when one knows the
// name, false when one answers that there is no such name, an error when none
// answers (no network: that is not a reason to call a host corporate).
func resolvable(host string, servers []string) (bool, error) {
	var last error = errors.New("список пуст")
	for _, s := range servers {
		if _, _, err := net.SplitHostPort(s); err != nil {
			s = net.JoinHostPort(s, "53")
		}
		r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, s)
		}}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		addrs, err := r.LookupHost(ctx, host)
		cancel()
		var dnsErr *net.DNSError
		switch {
		case err == nil && len(addrs) > 0:
			return true, nil
		case errors.As(err, &dnsErr) && dnsErr.IsNotFound:
			return false, nil
		}
		last = err
	}
	return false, fmt.Errorf("DNS %s не ответили: %v", strings.Join(servers, ", "), last)
}

// buildPiImport turns the host's models.json into a key-free models.json for the VM
// plus the box services that let pi reach (only) those providers. probe says
// how the sandbox reaches a provider's host.
func buildPiImport(src []byte, probe func(host string) (piNet, error)) (*piImportResult, error) {
	var f struct {
		Schema    string                    `json:"$schema,omitempty"`
		Providers map[string]map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(src, &f); err != nil {
		return nil, fmt.Errorf("models.json: %w", err)
	}
	res := &piImportResult{CAs: map[string][]byte{}}
	out := map[string]any{}
	if f.Schema != "" {
		out["$schema"] = f.Schema
	}
	outProviders := map[string]any{}
	services := map[string]config.Service{}
	envOwner := map[string]string{}
	var names []string
	ids := make([]string, 0, len(f.Providers))
	for id := range f.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		p := f.Providers[id]
		base, _ := p["baseUrl"].(string)
		u, err := url.Parse(base)
		if base == "" || err != nil || u.Hostname() == "" {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s: нет baseUrl — пропущен (встроенные провайдеры pi в VM не нужны)", id))
			continue
		}
		if reason := config.UnsafeBaseURL(base); reason != "" {
			// The URL is not printed: it is what may contain the secret.
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s: baseUrl %s — пропущен, уберите секрет из адреса", id, reason))
			continue
		}
		if u.Scheme != "https" || !publicHost(u.Hostname()) {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s: %s — не https-хост с именем, из VM он недоступен, пропущен", id, base))
			continue
		}
		nw, err := probe(u.Hostname())
		if err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s: %s — %v; пропущен", id, u.Hostname(), err))
			continue
		}
		api, _ := p["api"].(string)
		pp := piProvider{ID: id, Service: "pi-" + id, Env: piEnvName(id), Host: u.Hostname(), Headers: piHeaders(api), Net: nw}
		// Ids such as a-b and a.b give one variable, and with it one placeholder:
		// msb could then send one provider's key to the other's host.
		if other, taken := envOwner[pp.Env]; taken {
			return nil, fmt.Errorf("провайдеры %s и %s дают одну переменную %s: переименуйте один из них в models.json", other, id, pp.Env)
		}
		envOwner[pp.Env] = id
		cp := map[string]any{}
		for k, v := range p {
			switch k {
			case "apiKey":
				key, _ := v.(string)
				switch {
				case strings.HasPrefix(key, "!"):
					pp.HasKey = true
					if f := catFile(key); f != "" {
						pp.KeyFile = f // the command never runs in the VM; the key goes to the Keychain instead
					} else {
						res.Warnings = append(res.Warnings, fmt.Sprintf("%s: apiKey через команду (%s…) в VM не выполнить — ключ задайте сами: box login %s", id, strings.Fields(key + " x")[0], pp.Service))
					}
				case strings.HasPrefix(key, "$") && !strings.HasPrefix(key, "$$"):
					res.Warnings = append(res.Warnings, fmt.Sprintf("%s: ключ в переменной хоста %s — значение box не знает: box login %s", id, key, pp.Service))
					pp.HasKey = true
				case key != "":
					pp.HasKey, pp.Key = true, key
				}
			case "headers":
				res.Warnings = append(res.Warnings, fmt.Sprintf("%s: headers не переносятся (в них бывают ключи); добавьте нужные ссылками $NAME вручную", id))
			default:
				cp[k] = v
			}
		}
		if pp.HasKey {
			cp["apiKey"] = "$" + pp.Env
		}
		outProviders[id] = cp
		svc := config.Service{Host: pp.Host, DNS: nw.DNS}
		if nw.CA != nil {
			file := pp.Service + "-ca.pem"
			res.CAs[file] = nw.CA
			svc.UpstreamCA = "~/.config/box/" + file
		}
		if pp.HasKey {
			svc.Secret, svc.Env, svc.Headers = pp.Service, pp.Env, pp.Headers
		}
		services[pp.Service] = svc
		names = append(names, pp.Service)
		res.Providers = append(res.Providers, pp)
	}
	if len(res.Providers) == 0 {
		return nil, errors.New("в models.json нет провайдеров, до которых дойдёт VM (https-хост с именем)")
	}
	out["providers"] = outProviders
	var err error
	if res.Models, err = json.MarshalIndent(out, "", "  "); err != nil {
		return nil, err
	}
	res.Models = append(res.Models, '\n')
	if err := config.CheckPiModels(res.Models); err != nil {
		return nil, fmt.Errorf("внутренняя ошибка, в models.json для VM остался ключ: %w", err)
	}
	res.YAML, err = yaml.Marshal(map[string]any{
		"agents": map[string]any{"pi": map[string]any{
			"providers": names,
			"files": map[string]any{
				config.PiModelsPath:   map[string]string{"from": "~/.config/box/pi-models.json", "check": "pi-models"},
				config.PiSettingsPath: map[string]string{"from": "~/.config/box/pi-settings.json"},
			},
		}},
		"services": services,
	})
	res.YAML = append([]byte("# Сгенерировано box pi import — не править руками, повторный запуск перезапишет.\n"), res.YAML...)
	return res, err
}

// piChoice is pi's model choice in its settings.json: what box carries into the VM.
type piChoice struct {
	DefaultProvider      string   `json:"defaultProvider,omitempty"`
	DefaultModel         string   `json:"defaultModel,omitempty"`
	DefaultThinkingLevel string   `json:"defaultThinkingLevel,omitempty"`
	EnabledModels        []string `json:"enabledModels,omitempty"`
}

// piSettings builds pi's settings.json for the VM: the image's settings plus
// the model choice (the default model, the thinking level and the Ctrl+P list),
// limited to the providers pi has in the VM: the imported ones and anthropic,
// the Claude subscription. Without a usable default pi starts on anthropic.
func piSettings(choice []byte, providers []string) ([]byte, []string, error) {
	base, err := images.FS.ReadFile("pi/settings.json")
	if err != nil {
		return nil, nil, err
	}
	out := map[string]any{}
	if err := json.Unmarshal(base, &out); err != nil {
		return nil, nil, err
	}
	var c piChoice
	if len(choice) > 0 {
		if err := json.Unmarshal(choice, &c); err != nil {
			return nil, nil, fmt.Errorf("settings.json: %w", err)
		}
	}
	have := func(p string) bool { return p == "anthropic" || slices.Contains(providers, p) }
	var warns []string
	switch {
	case c.DefaultProvider != "" && have(c.DefaultProvider):
		out["defaultProvider"] = c.DefaultProvider
		if c.DefaultModel != "" {
			out["defaultModel"] = c.DefaultModel
		}
	case c.DefaultProvider != "":
		warns = append(warns, fmt.Sprintf("модель по умолчанию %s/%s: провайдера %s в VM нет — pi начнёт с Claude по подписке", c.DefaultProvider, c.DefaultModel, c.DefaultProvider))
	}
	if c.DefaultThinkingLevel != "" {
		out["defaultThinkingLevel"] = c.DefaultThinkingLevel
	}
	var enabled, dropped []string
	for _, m := range c.EnabledModels {
		if p, _, ok := strings.Cut(m, "/"); ok && !have(p) {
			dropped = append(dropped, m)
			continue
		}
		enabled = append(enabled, m)
	}
	if len(enabled) > 0 {
		out["enabledModels"] = enabled
	}
	if len(dropped) > 0 {
		warns = append(warns, "в Ctrl+P не будет "+strings.Join(dropped, ", ")+": их провайдеров в VM нет")
	}
	data, err := json.MarshalIndent(out, "", "  ")
	return append(data, '\n'), warns, err
}

func piSettingsFile() string { return filepath.Join(config.Dir(), "pi-settings.json") }

// piDefault is the model pi starts with in the VM: provider and model id, both
// empty when it is pi's own default (Claude on the subscription).
func piDefault() (provider, model string) {
	data, err := os.ReadFile(piSettingsFile())
	if err != nil {
		return "", ""
	}
	var c piChoice
	if json.Unmarshal(data, &c) != nil {
		return "", ""
	}
	return c.DefaultProvider, c.DefaultModel
}

// setPiDefault changes the default model in pi-settings.json; an empty
// provider leaves the choice to pi (Claude on the subscription).
func setPiDefault(provider, model string) error {
	data, err := os.ReadFile(piSettingsFile())
	if err != nil {
		return err
	}
	s := map[string]any{}
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("%s: %w", piSettingsFile(), err)
	}
	delete(s, "defaultProvider")
	delete(s, "defaultModel")
	if provider != "" {
		s["defaultProvider"] = provider
		if model != "" {
			s["defaultModel"] = model
		}
	}
	if data, err = json.MarshalIndent(s, "", "  "); err != nil {
		return err
	}
	return writeFileAtomic(piSettingsFile(), append(data, '\n'))
}

// piModels lists the models of the providers in pi-models.json: provider → model ids.
func piModels() (map[string][]string, error) {
	data, err := os.ReadFile(filepath.Join(config.Dir(), "pi-models.json"))
	if err != nil {
		return nil, err
	}
	return parsePiModels(data)
}

// piModelIDs are the model ids of one provider in a models.json.
func piModelIDs(data []byte, provider string) []string {
	m, _ := parsePiModels(data)
	return m[provider]
}

func parsePiModels(data []byte) (map[string][]string, error) {
	var f struct {
		Providers map[string]struct {
			Models []struct {
				ID string `json:"id"`
			} `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for id, p := range f.Providers {
		for _, m := range p.Models {
			out[id] = append(out[id], m.ID)
		}
	}
	return out, nil
}

// piHostModels is the host's models.json that box pi import reads by default.
func piHostModels() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".pi", "agent", "models.json")
}

// piPlan is what box pi import is about to write.
type piPlan struct {
	*piImportResult
	Settings []byte // pi-settings.json
}

// planPiImport reads the host's models.json, checks how the sandbox reaches
// each provider and builds the files, without writing anything.
func planPiImport(models string) (*piPlan, error) {
	src, err := os.ReadFile(models)
	if err != nil {
		return nil, err
	}
	cur, err := config.Load()
	if err != nil {
		return nil, err
	}
	res, err := buildPiImport(src, func(host string) (piNet, error) { return probePiHost(cur, host) })
	if err != nil {
		return nil, err
	}
	// The model choice made for box stays; the first time it comes from pi's
	// settings.json next to models.json.
	choice, err := os.ReadFile(piSettingsFile())
	if errors.Is(err, os.ErrNotExist) {
		choice, err = os.ReadFile(filepath.Join(filepath.Dir(models), "settings.json"))
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var ids []string
	for _, p := range res.Providers {
		ids = append(ids, p.ID)
	}
	settings, warns, err := piSettings(choice, ids)
	if err != nil {
		return nil, err
	}
	res.Warnings = append(res.Warnings, warns...)
	return &piPlan{res, settings}, nil
}

// write puts the plan's files in place and returns the config with them.
func (p *piPlan) write() (*config.Config, error) {
	dir := config.Dir()
	unlock, err := config.Lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	// Check the whole config with the new file before writing anything: a
	// provider that clashes with an existing service must not break every command.
	cfg, err := config.LoadWith(map[string][]byte{"pi-providers.yaml": p.YAML})
	if err != nil {
		return nil, fmt.Errorf("%w\nфайлы не изменены", err)
	}
	for file, ca := range p.CAs {
		if err := writeFileAtomic(filepath.Join(dir, file), ca); err != nil {
			return nil, err
		}
	}
	if err := writeFileAtomic(filepath.Join(dir, "pi-models.json"), p.Models); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(piSettingsFile(), p.Settings); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(filepath.Join(dir, "box.d", "pi-providers.yaml"), p.YAML); err != nil {
		return nil, err
	}
	// A new host must be resolvable by the sandbox resolver before the next session.
	if err := ensureDNS(cfg); err != nil {
		return nil, fmt.Errorf("DNS-резолвер: %w (box setup)", err)
	}
	return cfg, nil
}

// fileKey reports whether the host's models.json holds the provider's key
// itself (a value or a plain !cat <file>), so that box can take it.
func (p piProvider) fileKey() bool { return p.Key != "" || p.KeyFile != "" }

// storeKey puts the key from the host's models.json into the Keychain.
func (p piProvider) storeKey() error {
	key := p.Key
	if p.KeyFile != "" {
		data, err := os.ReadFile(p.KeyFile)
		if err != nil {
			return err
		}
		key = strings.TrimSpace(string(data))
	}
	if key == "" {
		return errors.New("пустой ключ")
	}
	return keychain.Set(p.Service, key)
}

// where is the provider's host with how the sandbox reaches it.
func (p piProvider) where() string {
	switch {
	case p.Net.DNS == "corp" && p.Net.CA != nil:
		return p.Host + " · корп. DNS и CA"
	case p.Net.DNS == "corp":
		return p.Host + " · корп. DNS"
	case p.Net.CA != nil:
		return p.Host + " · корп. CA"
	}
	return p.Host
}

// Where a provider's key is (keyState).
const (
	keyInFile = "ключ в файле"
	keyByHand = "ключ введёте сами"
)

// keyState says where the provider's key is: in box already, in the host's
// file (box can take it), or nowhere box can see.
func (p piProvider) keyState() string {
	switch {
	case !p.HasKey:
		return "без ключа"
	case keyInBox(p.Service):
		return "ключ уже в box"
	case p.fileKey():
		return keyInFile
	}
	return keyByHand
}

func keyInBox(secret string) bool {
	has, err := keychain.Exists(secret)
	return err == nil && has
}

func piImport(args []string) error {
	fs := flag.NewFlagSet("pi import", flag.ContinueOnError)
	models := fs.String("models", piHostModels(), "models.json хоста")
	store := fs.Bool("store-keys", false, "положить ключи из models.json в Keychain (box login pi-<провайдер>)")
	if _, err := parseFlags(fs, args, 0); err != nil {
		return err
	}
	plan, err := planPiImport(*models)
	if err != nil {
		return err
	}
	if _, err := plan.write(); err != nil {
		return err
	}
	for _, w := range plan.Warnings {
		fmt.Fprintln(os.Stderr, "box: предупреждение:", w)
	}
	for _, p := range plan.Providers {
		state := p.keyState()
		switch {
		case state == keyInFile && *store:
			if err := p.storeKey(); err != nil {
				return fmt.Errorf("%s: %w", p.ID, err)
			}
			state = "ключ сохранён в Keychain"
		case p.HasKey && !keyInBox(p.Service):
			state = "нужен ключ: box login " + p.Service
		}
		fmt.Fprintf(os.Stderr, "  %-22s %s — %s\n", p.ID, p.where(), state)
	}
	fmt.Fprintf(os.Stderr, "box: pi в VM начнёт с %s (сменить: box pi model)\n", piDefaultTitle())
	return nil
}

// piDefaultTitle names the model pi starts with in the VM.
func piDefaultTitle() string {
	p, m := piDefault()
	switch {
	case p == "" || p == "anthropic" && m == "":
		return "Claude по подписке"
	case m == "":
		return p
	}
	return p + "/" + m
}

// piOption is a model pi can start with: a provider's model or Claude.
type piOption struct {
	provider, model string // anthropic and "" for Claude on the subscription
	label, note     string
}

// piOptions lists what pi can start with in the VM: Claude on the subscription
// and the models of its own providers, each with the state of its key.
func piOptions(cfg *config.Config) []piOption {
	claude := "нужен вход: box login claude"
	if ok, err := hasToken(cfg.Services[cfg.Agents["pi"].LLM]); err == nil && ok {
		claude = "вход есть"
	}
	out := []piOption{{provider: "anthropic", label: "Claude по подписке", note: claude}}
	models, _ := piModels()
	for _, name := range cfg.Agents["pi"].Providers {
		id := strings.TrimPrefix(name, "pi-")
		note := "без ключа"
		if svc := cfg.Services[name]; svc.Secret != "" {
			note = "нет ключа: box login " + svc.Secret
			if ok, err := hasToken(svc); err == nil && ok {
				note = "ключ есть"
			}
		}
		for _, m := range models[id] {
			out = append(out, piOption{provider: id, model: m, label: id + "/" + m, note: note})
		}
	}
	return out
}

// pickPiModel asks for the model pi starts with; false: nothing chosen.
func pickPiModel(cfg *config.Config) (piOption, bool) {
	opts := piOptions(cfg)
	curProvider, curModel := piDefault()
	items := make([]choice, len(opts))
	at := 0
	for i, o := range opts {
		items[i] = choice{label: o.label, note: o.note}
		if o.provider == curProvider && o.model == curModel {
			at = i
		}
	}
	i, err := pickOne("Модель pi по умолчанию", items, at)
	if err != nil {
		return piOption{}, false
	}
	return opts[i], true
}

// piModel shows or sets the model pi starts with in the VM.
func piModel(args []string) error {
	if len(args) > 1 {
		return errors.New("использование: box pi model [<провайдер>/<модель> | claude]")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(cfg.Agents["pi"].Providers) == 0 {
		fmt.Fprintln(os.Stderr, "своих провайдеров у pi нет: он ходит в Claude по подписке. Перенести с этого компьютера: box pi import")
		return nil
	}
	opts := piOptions(cfg)
	var chosen piOption
	switch {
	case len(args) == 1:
		want := args[0]
		if want == "claude" || want == "anthropic" {
			want = opts[0].label
		}
		i := slices.IndexFunc(opts, func(o piOption) bool { return o.label == want })
		if i < 0 {
			return fmt.Errorf("нет модели %q; есть: claude, %s", args[0], strings.Join(piLabels(opts[1:]), ", "))
		}
		chosen = opts[i]
	case isTerminal():
		var ok bool
		if chosen, ok = pickPiModel(cfg); !ok {
			return errors.New("прервано, модель прежняя: " + piDefaultTitle())
		}
	default:
		p, m := piDefault()
		for _, o := range opts {
			mark := " "
			if o.provider == p && o.model == m || o.provider == "anthropic" && p == "" {
				mark = "*"
			}
			fmt.Printf("%s %-50s %s\n", mark, o.label, o.note)
		}
		return nil
	}
	if err := setPiDefault(chosen.provider, chosen.model); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "pi в VM начнёт с %s", piDefaultTitle())
	if !strings.HasPrefix(chosen.note, "ключ есть") && chosen.note != "вход есть" && chosen.note != "без ключа" {
		fmt.Fprintf(os.Stderr, " (%s)", chosen.note)
	}
	fmt.Fprintln(os.Stderr)
	return nil
}

func piLabels(opts []piOption) []string {
	out := make([]string, len(opts))
	for i, o := range opts {
		out[i] = o.label
	}
	return out
}
