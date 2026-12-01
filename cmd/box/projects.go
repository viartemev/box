package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"box/internal/config"
	"box/internal/sandbox"
)

// sessionFlags are the flags of box, box ask and box exec that shape the VM of
// one session: they win over box.yaml and the project profile.
type sessionFlags struct {
	cpus   int
	memory string
	mounts []sandbox.Mount
}

func (f *sessionFlags) register(fs *flag.FlagSet) {
	fs.IntVar(&f.cpus, "cpus", 0, "процессоров VM на эту сессию (вместо resources.cpus)")
	fs.StringVar(&f.memory, "memory", "", "память VM на эту сессию, например 8G (вместо resources.memory)")
	fs.Func("mount", "ещё папка хоста в VM: <папка>[:<путь в VM>][:ro|:rw], по умолчанию только чтение в /mnt/<имя>; можно несколько", func(v string) error {
		m, err := sandbox.ParseMount(v)
		if err != nil {
			return err
		}
		f.mounts = append(f.mounts, m)
		return nil
	})
}

// flagsSet returns the flags given on the command line.
func flagsSet(fs *flag.FlagSet) map[string]bool {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	return set
}

// apply puts the flags into the session, then the project profile of the
// working folder where the flags left the choice open. set holds the flags
// given on the command line. It returns the profile applied, if any.
func (f *sessionFlags) apply(cfg *config.Config, s *sandbox.Session, set map[string]bool) (*profile, error) {
	if set["cpus"] {
		if err := config.CheckCPUs(f.cpus); err != nil {
			return nil, fmt.Errorf("--cpus: %w", err)
		}
		s.CPUs = f.cpus
	}
	if set["memory"] {
		if err := config.CheckSize(f.memory); err != nil {
			return nil, fmt.Errorf("--memory: %w", err)
		}
		s.Memory = f.memory
	}
	if s.Mode == "task" {
		if len(f.mounts) > 0 {
			return nil, errors.New("--mount не работает с box task: с хоста ничего не монтируется, проект клонируется в VM")
		}
		return nil, nil
	}
	s.Mounts = f.mounts
	profiles, err := loadProfiles(cfg)
	if err != nil {
		return nil, err
	}
	p := profileFor(profiles, s.Workdir)
	if p == nil {
		return nil, nil
	}
	if changed := applyProfile(cfg, s, p, set); len(changed) > 0 {
		// A profile widens what the session can reach: it must not do so silently.
		fmt.Fprintf(os.Stderr, "box: профиль %s: %s\n", tilde(p.file), strings.Join(changed, ", "))
	}
	return p, nil
}

// profile holds a project's defaults: ~/.config/box/projects/<name>.yaml. It is
// read only from there, never from the repository: in box mode the agent
// writes to the project and would add a host to its own next session (ADR-002).
type profile struct {
	Path      string   `yaml:"path"`
	Agent     string   `yaml:"agent"`
	Docker    bool     `yaml:"docker"`
	Services  []string `yaml:"services"`
	Resources struct {
		CPUs   int    `yaml:"cpus"`
		Memory string `yaml:"memory"`
	} `yaml:"resources"`
	Mounts []string `yaml:"mounts"`

	file   string
	dir    string // Path resolved
	mounts []sandbox.Mount
}

func projectsDir() string { return filepath.Join(config.Dir(), "projects") }

// loadProfiles reads and checks every profile. One broken file stops every
// session, like a broken box.yaml: a profile ignored without a word would run
// the project with other settings than its owner wrote.
func loadProfiles(cfg *config.Config) ([]*profile, error) {
	files, _ := filepath.Glob(filepath.Join(projectsDir(), "*.yaml"))
	var out []*profile
	var errs []string
	byDir := map[string]string{}
	for _, file := range files {
		p, err := readProfile(cfg, file)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", tilde(file), err))
			continue
		}
		if other, ok := byDir[p.dir]; ok {
			errs = append(errs, fmt.Sprintf("%s: та же папка, что в %s", tilde(file), tilde(other)))
			continue
		}
		byDir[p.dir] = file
		out = append(out, p)
	}
	if len(errs) > 0 {
		return nil, errors.New("ошибки в профилях проектов:\n  " + strings.Join(errs, "\n  "))
	}
	return out, nil
}

func readProfile(cfg *config.Config, file string) (*profile, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	p := &profile{file: file}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true) // a misspelt field would be dropped silently
	if err := dec.Decode(p); err != nil && !errors.Is(err, io.EOF) {
		return nil, unknownFields(err)
	}
	path := config.ExpandHome(p.Path)
	if p.Path == "" || !filepath.IsAbs(path) {
		return nil, errors.New("path: нужна папка проекта, абсолютный путь или ~/…")
	}
	p.dir = filepath.Clean(path)
	if real, err := filepath.EvalSymlinks(p.dir); err == nil {
		p.dir = real
	}
	if _, ok := cfg.Agents[p.Agent]; p.Agent != "" && !ok {
		return nil, fmt.Errorf("agent: нет агента %q (есть: %s)", p.Agent, strings.Join(sortedAgentNames(cfg), ", "))
	}
	llm := cfg.LLMServices()
	for _, name := range p.Services {
		if _, ok := cfg.Services[name]; !ok {
			return nil, fmt.Errorf("services: нет сервиса %q в конфиге (box service list)", name)
		}
		// Another agent's LLM key stays with that agent (services --mode none).
		if llm[name] {
			return nil, fmt.Errorf("services: %s — LLM агента, его приносит в сессию сам агент", name)
		}
	}
	if p.Resources.CPUs != 0 {
		if err := config.CheckCPUs(p.Resources.CPUs); err != nil {
			return nil, fmt.Errorf("resources.cpus: %w", err)
		}
	}
	if p.Resources.Memory != "" {
		if err := config.CheckSize(p.Resources.Memory); err != nil {
			return nil, fmt.Errorf("resources.memory: %w", err)
		}
	}
	for _, spec := range p.Mounts {
		// A relative path would depend on where box is started.
		if host, _, _ := strings.Cut(spec, ":"); !filepath.IsAbs(config.ExpandHome(host)) {
			return nil, fmt.Errorf("mounts: %q — нужен абсолютный путь или ~/…", spec)
		}
		m, err := sandbox.ParseMount(spec)
		if err != nil {
			return nil, fmt.Errorf("mounts: %w", err)
		}
		p.mounts = append(p.mounts, m)
	}
	return p, nil
}

var unknownField = regexp.MustCompile(`^line (\d+): field (\S+) not found in type`)

// unknownFields says in plain words which fields a profile may not have: mode
// settings such as on_violation are not among them on purpose.
func unknownFields(err error) error {
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return err
	}
	var lines []string
	for _, e := range te.Errors {
		if m := unknownField.FindStringSubmatch(e); m != nil {
			e = fmt.Sprintf("строка %s: неизвестное поле %s (есть: path, agent, docker, services, resources: {cpus, memory}, mounts)", m[1], m[2])
		}
		lines = append(lines, e)
	}
	return errors.New(strings.Join(lines, "; "))
}

// profileFor returns the profile of the folder: the one with the longest path
// that is the folder or a parent of it.
func profileFor(profiles []*profile, workdir string) *profile {
	dir, err := filepath.Abs(workdir)
	if err != nil {
		return nil
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	var best *profile
	for _, p := range profiles {
		if (dir == p.dir || strings.HasPrefix(dir, p.dir+"/")) && (best == nil || len(p.dir) > len(best.dir)) {
			best = p
		}
	}
	return best
}

// applyProfile applies the profile where flags (set) left the choice open and
// returns what it changed, for the line printed at start.
func applyProfile(cfg *config.Config, s *sandbox.Session, p *profile, set map[string]bool) []string {
	var changed []string
	if p.Agent != "" && !set["agent"] {
		if p.Agent != s.Agent {
			changed = append(changed, "агент "+p.Agent)
		}
		s.Agent = p.Agent
	}
	base, _ := sandbox.SessionServices(cfg, *s)
	for _, name := range p.Services {
		if !slices.Contains(base, name) {
			changed = append(changed, "+"+name)
		}
		if !slices.Contains(s.Services, name) {
			s.Services = append(s.Services, name)
		}
	}
	if p.Docker && !set["docker"] && !s.Docker {
		s.Docker = true
		changed = append(changed, "docker")
	}
	if p.Resources.CPUs != 0 && !set["cpus"] {
		s.CPUs = p.Resources.CPUs
		changed = append(changed, fmt.Sprintf("%d CPU", p.Resources.CPUs))
	}
	if p.Resources.Memory != "" && !set["memory"] {
		s.Memory = p.Resources.Memory
		changed = append(changed, p.Resources.Memory+" памяти")
	}
	// A mount from the command line replaces the profile's at the same VM path:
	// --mount ~/x:rw over the profile's ~/x:ro.
	var mounts []sandbox.Mount
	for _, m := range p.mounts {
		if slices.ContainsFunc(s.Mounts, func(o sandbox.Mount) bool { return o.Guest == m.Guest }) {
			continue
		}
		// box ask stays read-only: the profile's writable folder is mounted read-only there.
		if m.RW && cfg.Modes[s.Mode].Mount != "rw" {
			m.RW = false
		}
		mode := ":ro"
		if m.RW {
			mode = ":rw"
		}
		mounts = append(mounts, m)
		changed = append(changed, "+"+tilde(m.Host)+mode)
	}
	s.Mounts = append(mounts, s.Mounts...)
	return changed
}

// tilde shortens a path in the home directory for messages.
func tilde(path string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if rest, ok := strings.CutPrefix(path, home+"/"); ok {
		return "~/" + rest
	}
	return path
}

const projectsUsage = `box project — настройки для папки проекта: ~/.config/box/projects/<имя>.yaml

  box project                    список настроек и какая применится здесь
  box project init [папка] [--agent A] [--docker] [--service S]… [--cpus N] [--memory 8G] [--mount …]… [--name имя]
                                 создать настройки папки (по умолчанию текущей) без ручного YAML

Профиль применяется к box, box ask "вопрос", box --untrusted и box exec в папке проекта или ниже; из
нескольких — с самым длинным path. Флаги командной строки важнее профиля.

  path: ~/Projects/shop          # папка проекта (или её родитель)
  agent: codex                   # агент, если нет --agent
  docker: true                   # как --docker
  services: [sonar]              # добавить к сервисам режима (только из конфига)
  resources: {cpus: 8, memory: 12G}
  mounts: [~/Projects/shared-proto:ro]   # как --mount; в box ask "вопрос" и --untrusted — только чтение

Откуда взялась каждая настройка сессии — box --dry-run.
`

// projectsShow lists the profiles and tells which one applies here.
func projectsShow() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	profiles, err := loadProfiles(cfg)
	if err != nil {
		return err
	}
	if len(profiles) == 0 {
		fmt.Printf("настроек проектов нет: %s/<имя>.yaml (box project help)\n", tilde(projectsDir()))
		return nil
	}
	current := profileFor(profiles, ".")
	for _, p := range profiles {
		mark := ""
		if p == current {
			mark = "  ← применится в текущей папке"
		}
		fmt.Printf("%-24s %s%s\n", filepath.Base(p.file), tilde(p.dir), mark)
	}
	if current == nil {
		fmt.Println("к текущей папке не применяется ни один")
	}
	return nil
}

// projectCommands are box project and box project init.
var projectCommands = []command{
	{run: noArgs(projectsShow)},
	{name: "init", run: projectInit},
}

var projectName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// projectFile is a profile as projectInit writes it: only what was asked for.
type projectFile struct {
	Path      string   `yaml:"path"`
	Agent     string   `yaml:"agent,omitempty"`
	Docker    bool     `yaml:"docker,omitempty"`
	Services  []string `yaml:"services,omitempty"`
	Resources *struct {
		CPUs   int    `yaml:"cpus,omitempty"`
		Memory string `yaml:"memory,omitempty"`
	} `yaml:"resources,omitempty"`
	Mounts []string `yaml:"mounts,omitempty"`
}

// projectInit is box project init [папка] [флаги]: it writes
// ~/.config/box/projects/<имя>.yaml and checks it like a session would.
func projectInit(args []string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("project init", flag.ContinueOnError)
	agent := fs.String("agent", "", "агент проекта")
	docker := fs.Bool("docker", false, "Docker внутри песочницы")
	name := fs.String("name", "", "имя файла в projects/, по умолчанию имя папки")
	cpus := fs.Int("cpus", 0, "процессоров VM")
	memory := fs.String("memory", "", "память VM, например 8G")
	var services, mounts []string
	fs.Func("service", "сервис из конфига к сервисам режима; можно несколько", func(v string) error {
		services = append(services, v)
		return nil
	})
	fs.Func("mount", "ещё папка хоста: <папка>[:<путь в VM>][:ro|:rw]; можно несколько", func(v string) error {
		mounts = append(mounts, v)
		return nil
	})
	pos, err := parseFlags(fs, args, 1)
	if err != nil {
		return err
	}
	folder := "."
	if len(pos) == 1 {
		folder = pos[0]
	}
	dir, err := filepath.Abs(config.ExpandHome(folder))
	if err != nil {
		return err
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return fmt.Errorf("%s: нет такой папки", folder)
	}
	if *name == "" {
		*name = filepath.Base(dir)
	}
	if !projectName.MatchString(*name) {
		return fmt.Errorf("имя %q не годится для файла: буквы, цифры, . _ - (задайте --name)", *name)
	}
	f := projectFile{Path: tilde(dir), Agent: *agent, Docker: *docker, Services: services, Mounts: mounts}
	if *cpus != 0 || *memory != "" {
		f.Resources = &struct {
			CPUs   int    `yaml:"cpus,omitempty"`
			Memory string `yaml:"memory,omitempty"`
		}{*cpus, *memory}
	}
	data, err := yaml.Marshal(f)
	if err != nil {
		return err
	}
	file := filepath.Join(projectsDir(), *name+".yaml")
	if err := os.MkdirAll(projectsDir(), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s уже есть: правьте его или задайте другое --name", tilde(file))
	}
	if err != nil {
		return err
	}
	_, werr := out.Write(data)
	if cerr := out.Close(); werr == nil {
		werr = cerr
	}
	// The file is ours (O_EXCL): one that a session would refuse is not left behind.
	if err := werr; err != nil {
		os.Remove(file)
		return err
	}
	if _, err := loadProfiles(cfg); err != nil {
		os.Remove(file)
		return err
	}
	fmt.Printf("создано %s:\n%s", tilde(file), data)
	fmt.Println("что получит сессия: box --dry-run", folder)
	return nil
}
