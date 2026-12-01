package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	catalogfs "box/catalog"
	"box/internal/config"
)

// A catalog is what box setup offers: roles, the services they choose from and
// the part common to all of them. The format, for the embedded default (catalog/
// in the box repository) and for a company catalog read over it
// (~/.config/box/catalog, see catalogdir.go):
//
//	company.yaml          the part common to every role: corporate DNS, the CA's name
//	services/<name>.yaml  one company service, the fields of services.<name> in box.yaml
//	roles/<name>.yaml     a role (developer, analyst): its agents and services
//
// A profile is a role. box setup asks who the person is and marks the role's
// agents and services; the profile installed is company.yaml, the role's config
// and the chosen services only: a service not chosen is not in the config at
// all, and no token goes to its host.
type catalog struct {
	caDomain string         // company.yaml: the domain of the corporate CA (corp_ca_domain)
	common   map[string]any // company.yaml: config
	services []catalogService
	roles    []role
}

type catalogService struct {
	name   string
	svc    config.Service
	fields map[string]any // the file as written
}

// role is a profile: who the person is and what they work with by default.
type role struct {
	name        string // the file's name: dev
	title       string // Разработчик
	description string
	agents      []string // the first one is the default agent
	services    []string // of the catalog, marked by default
	config      map[string]any
}

type companyFile struct {
	CorpCADomain string         `yaml:"corp_ca_domain"`
	Config       map[string]any `yaml:"config"`
}

type roleFile struct {
	Title       string         `yaml:"title"`
	Description string         `yaml:"description"`
	Agents      []string       `yaml:"agents"`
	Services    []string       `yaml:"services"`
	Config      map[string]any `yaml:"config"`
}

// builtinCatalog is the catalog embedded in box: the default one, without any
// catalog of the company.
func builtinCatalog() (*catalog, error) { return readCatalog(catalogfs.FS) }

func decodeStrict(data []byte, v any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	return dec.Decode(v)
}

// readCatalog reads the catalog of one FS: the embedded catalog/ alone or a
// company catalog alone (box catalog --check).
func readCatalog(fsys fs.FS) (*catalog, error) { return readCatalogLayers(fsys) }

// readCatalogLayers reads the catalog of several FS in order: a file of a later
// layer replaces the file with the same name of an earlier one, and roles are
// checked against the services of the whole result. So a company catalog adds
// its services and roles without repeating the base ones, and a role may name a
// service of either layer.
func readCatalogLayers(layers ...fs.FS) (*catalog, error) {
	files, err := catalogFiles(layers)
	if err != nil {
		return nil, err
	}
	c := &catalog{}
	if data, ok := files["company.yaml"]; ok {
		var f companyFile
		if err := decodeStrict(data, &f); err != nil {
			return nil, fmt.Errorf("каталог: company.yaml: %w", err)
		}
		c.caDomain, c.common = f.CorpCADomain, f.Config
	}
	for _, f := range catalogNames(files, "services/") {
		name := strings.TrimSuffix(path.Base(f), ".yaml")
		if !config.ServiceName.MatchString(name) {
			return nil, fmt.Errorf("каталог: %s: имя сервиса — имя файла, из a-z, 0-9 и -: %q", f, name)
		}
		data := files[f]
		s := catalogService{name: name}
		if err := yaml.Unmarshal(data, &s.fields); err != nil || len(s.fields) == 0 {
			return nil, fmt.Errorf("каталог: %s: нужны поля сервиса (host, description…), как у services.%s в box.yaml", f, name)
		}
		if err := decodeStrict(data, &s.svc); err != nil {
			return nil, fmt.Errorf("каталог: %s: %w", f, err)
		}
		c.services = append(c.services, s)
	}
	for _, f := range catalogNames(files, "roles/") {
		data := files[f]
		var rf roleFile
		if err := decodeStrict(data, &rf); err != nil {
			return nil, fmt.Errorf("каталог: %s: %w", f, err)
		}
		r := role{name: strings.TrimSuffix(path.Base(f), ".yaml"), title: strings.TrimSpace(rf.Title),
			description: rf.Description, agents: rf.Agents, services: rf.Services, config: rf.Config}
		if r.title == "" || len(r.agents) == 0 {
			return nil, fmt.Errorf("каталог: %s: роли нужны title и agents", f)
		}
		for _, s := range r.services {
			if !slices.Contains(c.names(), s) {
				return nil, fmt.Errorf("каталог: %s: нет сервиса %q в services/ (есть: %s)", f, s, strings.Join(c.names(), ", "))
			}
		}
		c.roles = append(c.roles, r)
	}
	if len(c.roles) == 0 {
		return nil, errors.New("каталог: roles/: нет ни одной роли")
	}
	// The developer first: box is a tool for development.
	slices.SortStableFunc(c.roles, func(a, b role) int {
		return strings.Compare(strings.TrimPrefix(a.name, "dev"), strings.TrimPrefix(b.name, "dev"))
	})
	return c, nil
}

// catalogFiles reads the files of every layer into one map: unlike fs.Glob it
// hands back a merged catalog, a file of a later layer replacing the same name
// of an earlier one.
func catalogFiles(layers []fs.FS) (map[string][]byte, error) {
	files := map[string][]byte{}
	for _, fsys := range layers {
		names := []string{"company.yaml"}
		for _, pattern := range []string{"services/*.yaml", "roles/*.yaml"} {
			matched, err := fs.Glob(fsys, pattern)
			if err != nil {
				return nil, err
			}
			names = append(names, matched...)
		}
		for _, name := range names {
			data, err := fs.ReadFile(fsys, name)
			if errors.Is(err, fs.ErrNotExist) {
				continue // not in this layer: the one below stays
			}
			if err != nil {
				return nil, err
			}
			files[name] = data
		}
	}
	return files, nil
}

// catalogNames lists the files under dir in name order.
func catalogNames(files map[string][]byte, dir string) []string {
	var names []string
	for name := range files {
		if strings.HasPrefix(name, dir) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func (c *catalog) names() []string {
	var out []string
	for _, s := range c.services {
		out = append(out, s.name)
	}
	return out
}

// role finds a role by name.
func (c *catalog) role(name string) (*role, error) {
	var names []string
	for i := range c.roles {
		if c.roles[i].name == name {
			return &c.roles[i], nil
		}
		names = append(names, c.roles[i].name)
	}
	return nil, fmt.Errorf("нет профиля %q (есть: %s)", name, strings.Join(names, ", "))
}

// profile assembles the profile of a role with the chosen services, in the
// format of box.yaml. nil chooses the role's own services.
func (c *catalog) profile(r *role, chosen []string) ([]byte, error) {
	if chosen == nil {
		chosen = r.services
	}
	for _, n := range chosen {
		if !slices.Contains(c.names(), n) {
			return nil, fmt.Errorf("нет сервиса %q (есть: %s)", n, strings.Join(c.names(), ", "))
		}
	}
	services := map[string]any{}
	for _, s := range c.services {
		if slices.Contains(chosen, s.name) {
			services[s.name] = s.fields
		}
	}
	doc := map[string]any{}
	mergeYAML(doc, c.common)
	mergeYAML(doc, r.config)
	if len(services) > 0 {
		mergeYAML(doc, map[string]any{"services": services})
	}
	var b bytes.Buffer
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return b.Bytes(), enc.Close()
}

// mergeYAML lays src over dst: mappings merge by key, anything else replaces.
func mergeYAML(dst, src map[string]any) {
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				mergeYAML(dm, sm)
				continue
			}
			dm := map[string]any{}
			mergeYAML(dm, sm)
			dst[k] = dm
			continue
		}
		dst[k] = v
	}
}
