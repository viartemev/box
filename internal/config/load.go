package config

import (
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"
)

//go:embed default.yaml
var defaultYAML []byte

// Dir is box's own config directory: ~/.config/box.
func Dir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "box")
}

// ProfileFile is the profile in box.d (box setup): the role's services —
// GitLab, Jira — and the corporate DNS. Unlike the other files of box.d it is applied
// before box.yaml, so that the user's own file can change any of its fields.
const ProfileFile = "00-profile.yaml"

// ProfilePath is where box setup puts the profile.
func ProfilePath() string { return filepath.Join(Dir(), "box.d", ProfileFile) }

// Load returns the built-in defaults overlaid with the profile (a role),
// ~/.config/box/box.yaml and box.d, whichever are present.
func Load() (*Config, error) { return LoadWith(nil) }

// Builtin returns the built-in config alone, without any file of the user.
func Builtin() (*Config, error) {
	var c Config
	if err := checkFields(defaultYAML); err != nil {
		return nil, fmt.Errorf("встроенный конфиг: %w", err)
	}
	if err := yaml.Unmarshal(defaultYAML, &c); err != nil {
		return nil, fmt.Errorf("встроенный конфиг: %w", err)
	}
	return &c, nil
}

// LoadWith loads the config as if the files of box.d named in parts had the
// given content (nil: as if the file were absent). Nothing is written, so a
// command can check its change before it touches the disk: a broken config
// would stop every box command, the one that fixes it included.
//
// Layers, each overlaying the previous one: the built-in config, the company
// profile (box.d/00-profile.yaml), box.yaml, then the rest of box.d in name order.
func LoadWith(parts map[string][]byte) (*Config, error) {
	c, err := assemble(parts)
	if err != nil {
		return nil, err
	}
	return c, c.validate()
}

// assemble layers the built-in config and the user's files.
func assemble(parts map[string][]byte) (c *Config, err error) {
	c, err = Builtin()
	if err != nil {
		return nil, err
	}
	// Generated pieces (box pi import, box service add) live in box.d/*.yaml and
	// overlay box.yaml. The profile is the exception: it goes under box.yaml.
	dir := filepath.Join(Dir(), "box.d")
	// read returns a file's content, or its candidate from parts; nil if absent.
	read := func(path string) ([]byte, error) {
		if data, ok := parts[filepath.Base(path)]; ok && filepath.Dir(path) == dir {
			return data, nil
		}
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return data, err
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.yaml"))
	// A hand-written box.d/sonar.yml is as much a part of the config: skipping
	// it silently would leave the user wondering where the service went.
	yml, _ := filepath.Glob(filepath.Join(dir, "*.yml"))
	files = append(files, yml...)
	for name := range parts {
		if path := filepath.Join(dir, name); !slices.Contains(files, path) {
			files = append(files, path)
		}
	}
	sort.Strings(files)
	files = slices.DeleteFunc(files, func(f string) bool { return filepath.Base(f) == ProfileFile })
	layers := append([]string{ProfilePath(), filepath.Join(Dir(), "box.yaml")}, files...)
	for _, file := range layers {
		data, err := read(file)
		if err != nil {
			return nil, err
		}
		if data == nil {
			continue
		}
		if err := c.overlay(data, file); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
	}
	for name, s := range c.Services {
		s.UpstreamCA = ExpandHome(s.UpstreamCA)
		c.Services[name] = s
	}
	for name, a := range c.Agents {
		for vm, f := range a.Files {
			f.From = ExpandHome(f.From)
			a.Files[vm] = f
		}
		c.Agents[name] = a
	}
	for name, m := range c.MCP {
		if m.Transport == "" {
			m.Transport = "http"
			c.MCP[name] = m
		}
	}
	return c, nil
}

// overlay applies a user file over c. Services and agents are merged field by
// field: `services.gitlab.host` alone changes the host and keeps the secret,
// headers and the rest. Plain yaml.Unmarshal would replace the whole entry and
// silently leave a service without its secret. Lists (headers) are replaced as
// a whole. Modes are built in: a file may not change them. file is where data
// comes from.
func (c *Config) overlay(data []byte, file string) error {
	if err := checkFields(data); err != nil {
		return err
	}
	var entries struct {
		Services     map[string]yaml.Node `yaml:"services"`
		Agents       map[string]yaml.Node `yaml:"agents"`
		Modes        map[string]yaml.Node `yaml:"modes"`
		Tools        map[string]yaml.Node `yaml:"tools"`
		MCP          map[string]yaml.Node `yaml:"mcp"`
		Toolchains   map[string]yaml.Node `yaml:"toolchains"`
		DefaultAgent *string              `yaml:"default_agent"`
	}
	if err := yaml.Unmarshal(data, &entries); err != nil {
		return err
	}
	// The other sections are decoded as usual, without the maps: the decoder
	// would write whole entries into them.
	rest := *c
	rest.Services, rest.Agents, rest.Modes, rest.Tools, rest.Toolchains, rest.MCP = nil, nil, nil, nil, nil, nil
	if err := yaml.Unmarshal(data, &rest); err != nil {
		return err
	}
	rest.Services, rest.Agents, rest.Modes, rest.Tools, rest.Toolchains, rest.MCP = c.Services, c.Agents, c.Modes, c.Tools, c.Toolchains, c.MCP
	*c = rest
	if entries.DefaultAgent != nil {
		c.DefaultAgentFrom = append(slices.Clone(c.DefaultAgentFrom), file)
	}
	// A mirror changes one variable (the registry URL) and keeps the others.
	if err := mergeEntries(&c.Toolchains, entries.Toolchains, func(t *Toolchain) {
		t.Env, t.OffEnv = maps.Clone(t.Env), maps.Clone(t.OffEnv)
	}); err != nil {
		return err
	}
	if err := mergeEntries(&c.Services, entries.Services, func(s *Service) {
		// Decoding into an existing map would also change the built-in entry's copy.
		s.Expose = maps.Clone(s.Expose)
	}); err != nil {
		return err
	}
	for name := range entries.Services {
		if c.ServiceFrom == nil {
			c.ServiceFrom = map[string]string{}
		}
		c.ServiceFrom[name] = file
	}
	if err := mergeEntries(&c.Agents, entries.Agents, func(a *Agent) {
		a.Files = maps.Clone(a.Files)
		a.Env = maps.Clone(a.Env)
	}); err != nil {
		return err
	}
	if err := mergeEntries(&c.Tools, entries.Tools, nil); err != nil {
		return err
	}
	if err := mergeEntries(&c.MCP, entries.MCP, nil); err != nil {
		return err
	}
	if len(entries.Modes) > 0 {
		return errors.New("modes: режимы встроены в box (box, ask, untrusted, task, bb); сервис включают в режим его полем modes: services.<имя>.modes")
	}
	return nil
}

// checkFields refuses keys the config has no field for. yaml.v3 skips them
// silently, and a typo would quietly drop a protection: `header:` for
// `headers:` lets the token into any header, `fork_namespce:` pushes to the
// project. KnownFields does not help: it exists only on yaml.Decoder, while the
// entries of services, agents, modes and tools are decoded from nodes to merge
// them field by field. So the document is walked against the types here.
func checkFields(data []byte) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return err
	}
	errs := unknownFields(&doc, reflect.TypeFor[Config](), "")
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errors.New(errs[0])
	}
	return errors.New("ошибки в конфиге:\n  " + strings.Join(errs, "\n  "))
}

// unknownFields lists the keys of n that type t would ignore, with their path
// in the config, in document order.
func unknownFields(n *yaml.Node, t reflect.Type, path string) []string {
	for n.Kind == yaml.AliasNode && n.Alias != nil {
		n = n.Alias
	}
	if n.Kind == yaml.DocumentNode {
		var errs []string
		for _, c := range n.Content {
			errs = append(errs, unknownFields(c, t, path)...)
		}
		return errs
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if n.Kind != yaml.MappingNode || (t.Kind() != reflect.Struct && t.Kind() != reflect.Map) {
		return nil
	}
	var known map[string]reflect.Type
	if t.Kind() == reflect.Struct {
		known = yamlFields(t)
	}
	var errs []string
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		// "<<: *anchor" merges the anchor's keys into this mapping.
		if k.ShortTag() == "!!merge" {
			if v.Kind == yaml.SequenceNode {
				for _, m := range v.Content {
					errs = append(errs, unknownFields(m, t, path)...)
				}
			} else {
				errs = append(errs, unknownFields(v, t, path)...)
			}
			continue
		}
		at := k.Value
		if path != "" {
			at = path + "." + k.Value
		}
		if t.Kind() == reflect.Map {
			errs = append(errs, unknownFields(v, t.Elem(), at)...)
			continue
		}
		ft, ok := known[k.Value]
		if !ok {
			msg := fmt.Sprintf("неизвестное поле %q (строка %d)", k.Value, k.Line)
			if path != "" {
				msg = path + ": " + msg
			}
			errs = append(errs, msg)
			continue
		}
		errs = append(errs, unknownFields(v, ft, at)...)
	}
	return errs
}

// yamlFields maps the YAML keys of a struct to their types, the way yaml.v3
// names fields: the tag, else the lowercased field name; inline structs add theirs.
func yamlFields(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for f := range t.Fields() {
		tag := f.Tag.Get("yaml")
		if !f.IsExported() || tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if slices.Contains(strings.Split(opts, ","), "inline") {
			maps.Copy(out, yamlFields(f.Type))
			continue
		}
		if name == "" {
			name = strings.ToLower(f.Name)
		}
		out[name] = f.Type
	}
	return out
}

func mergeEntries[V any](dst *map[string]V, src map[string]yaml.Node, prepare func(*V)) error {
	if *dst == nil && len(src) > 0 {
		*dst = map[string]V{}
	}
	for name, node := range src {
		v := (*dst)[name]
		if prepare != nil {
			prepare(&v)
		}
		if err := node.Decode(&v); err != nil {
			return err
		}
		(*dst)[name] = v
	}
	return nil
}

// Lock serializes commands that rewrite box.d: two of them at once would each
// check its own change against a config the other is about to replace.
func Lock() (unlock func(), err error) {
	if err := os.MkdirAll(Dir(), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(Dir(), ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}
