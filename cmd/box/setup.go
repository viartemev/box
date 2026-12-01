package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"box/images"
	"box/internal/auth"
	"box/internal/config"
	"box/internal/dns"
	"box/internal/gitlab"
	"box/internal/keychain"
	"box/internal/sandbox"
)

func boxHome() string { return dns.Home() }

func setup() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if _, err := sandbox.Msb(); err != nil {
		return err
	}
	if err := dns.Install(cfg); err != nil {
		return err
	}
	// Install waits only for the process. An upstream that does not answer
	// (corporate DNS without VPN) does not undo the install: doctor shows it.
	fmt.Fprintf(os.Stderr, "box: DNS-резолвер установлен (%s)\n", dns.ServiceName)
	return doctor(nil)
}

const imagesUsage = "использование: box images build [<агент>… | --machine | --all]"

// imagesBuild is box images build. Images are built on demand: an agent's on
// its first session, the bb machine's for bb. Without arguments it rebuilds the
// images already in msb (after an update of box), the named agents' otherwise.
func imagesBuild(cfg *config.Config, args []string) error {
	fs := flag.NewFlagSet("images build", flag.ContinueOnError)
	var all, machine bool
	fs.BoolVar(&all, "all", false, "все образы")
	fs.BoolVar(&machine, "machine", false, "образ машин")
	names, err := parseFlags(fs, args, -1)
	if err != nil {
		return err
	}
	for _, a := range names {
		if _, ok := cfg.Agents[a]; !ok {
			return fmt.Errorf("нет агента %q (есть: %s)", a, strings.Join(sortedAgentNames(cfg), ", "))
		}
	}
	switch {
	case all && (machine || len(names) > 0):
		return errors.New(imagesUsage)
	case all:
		for _, name := range sortedAgentNames(cfg) {
			if cfg.Agents[name].Build != "" {
				names = append(names, name)
			} else {
				fmt.Fprintf(os.Stderr, "box: у агента %s нет build — образ %s не собираю\n", name, cfg.Agents[name].Image)
			}
		}
		machine = true
	case len(names) == 0 && !machine:
		loaded, hasMachine, err := loadedImages(cfg)
		if err != nil {
			return err
		}
		if len(loaded) == 0 && !hasMachine {
			fmt.Fprintln(os.Stderr, "box: образов ещё нет — образ агента соберётся при его первом запуске.\n  Собрать сейчас: box images build <агент> (или --all — все, --machine — машину)")
			return nil
		}
		names = slices.DeleteFunc(loaded, func(n string) bool { return !staleImage(cfg, cfg.Agents[n].Image) })
		machine = hasMachine && staleImage(cfg, cfg.Machine.Image)
		if len(names) == 0 && !machine {
			fmt.Fprintln(os.Stderr, "box: собранные образы актуальны. Пересобрать всё равно: box images build <агент> | --machine | --all")
			return nil
		}
	}
	return buildAgentImages(cfg, names, machine, os.Stderr)
}

// buildAgentImages builds box-base, the agents' images and, with machine, the
// bb machine image with Docker and loads them into msb. Output goes to out.
func buildAgentImages(cfg *config.Config, names []string, machine bool, out io.Writer) error {
	b, done, err := newImageBuilder(out)
	if err != nil {
		return err
	}
	defer done()
	if err := b.build(baseImage, b.dir("base"), false, false); err != nil {
		return err
	}
	built := map[string]bool{}
	buildAgent := func(name string) error {
		a := cfg.Agents[name]
		if a.Build == "" {
			return fmt.Errorf("нет образа %s, и неизвестно, где его собрать (agents.%s.build)", a.Image, name)
		}
		built[name] = true
		if err := b.build(a.Image, b.dir(a.Build), true, true); err != nil {
			return err
		}
		return markImagesBuilt(cfg, a.Image)
	}
	for _, name := range names {
		if err := buildAgent(name); err != nil {
			return err
		}
	}
	if machine {
		// The bb machine image is made of the agent images: they must be in Docker.
		for _, name := range cfg.Machine.Agents {
			if !built[name] && !b.dockerHas(cfg.Agents[name].Image) {
				if err := buildAgent(name); err != nil {
					return err
				}
			}
		}
		if err := b.buildMachine(cfg); err != nil {
			return err
		}
		return markImagesBuilt(cfg, cfg.Machine.Image)
	}
	return nil
}

// loadedImages lists the agents whose images msb has and whether it has the bb machine image.
func loadedImages(cfg *config.Config) (agents []string, machine bool, err error) {
	msb, err := sandbox.Msb()
	if err != nil {
		return nil, false, err
	}
	out, err := exec.Command(msb, "image", "ls").Output()
	if err != nil {
		return nil, false, err
	}
	has := func(ref string) bool {
		if !strings.Contains(ref, ":") {
			ref += ":latest"
		}
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.Fields(line); len(f) > 0 && f[0] == ref {
				return true
			}
		}
		return false
	}
	for _, name := range sortedAgentNames(cfg) {
		if has(cfg.Agents[name].Image) {
			agents = append(agents, name)
		}
	}
	return agents, has(cfg.Machine.Image), nil
}

const baseImage = "box-base:latest"

// ensureImage builds the agent's image if msb has none, so that a new agent
// starts with plain `box --agent X` instead of an error asking for box images build.
func ensureImage(cfg *config.Config, name string) error {
	a := cfg.Agents[name]
	if ok, err := imageLoaded(a.Image); err != nil || ok {
		return nil // unknown: msb itself will say what is wrong
	}
	if a.Build == "" {
		return fmt.Errorf("нет образа %s, и неизвестно, где его собрать (agents.%s.build)", a.Image, name)
	}
	fmt.Fprintf(os.Stderr, "box: образа %s ещё нет — собираю, это один раз\n", a.Image)
	b, done, err := newImageBuilder(os.Stderr)
	if err != nil {
		return fmt.Errorf("нет образа %s: %w", a.Image, err)
	}
	defer done()
	if !b.dockerHas(baseImage) {
		if err := b.build(baseImage, b.dir("base"), false, false); err != nil {
			return err
		}
	}
	if err := b.build(a.Image, b.dir(a.Build), true, true); err != nil {
		return err
	}
	return markImagesBuilt(cfg, a.Image)
}

// imageLoaded reports whether msb has the image (name:tag, :latest by default).
func imageLoaded(ref string) (bool, error) {
	msb, err := sandbox.Msb()
	if err != nil {
		return false, err
	}
	out, err := exec.Command(msb, "image", "ls").Output()
	if err != nil {
		return false, err
	}
	if !strings.Contains(ref, ":") {
		ref += ":latest"
	}
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) > 0 && f[0] == ref {
			return true, nil
		}
	}
	return false, nil
}

// imageBuilder builds sandbox images with Docker from the image sources built
// into box (extracted to src) or from a host directory, and loads them into msb.
type imageBuilder struct {
	docker, msb, src string
	out              io.Writer // progress and Docker's output
}

func newImageBuilder(out io.Writer) (*imageBuilder, func(), error) {
	docker, err := exec.LookPath("docker")
	if err != nil {
		return nil, nil, errors.New("для сборки образов нужен Docker")
	}
	msb, err := sandbox.Msb()
	if err != nil {
		return nil, nil, err
	}
	src, err := os.MkdirTemp("", "box-images-")
	if err != nil {
		return nil, nil, err
	}
	done := func() { os.RemoveAll(src) }
	if err := extract(src); err != nil {
		done()
		return nil, nil, err
	}
	return &imageBuilder{docker: docker, msb: msb, src: src, out: out}, done, nil
}

// dir resolves agents.<name>.build: a host directory (~/… or absolute) or a
// directory of the built-in image sources.
func (b *imageBuilder) dir(build string) string {
	if strings.HasPrefix(build, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, build[2:])
	}
	if filepath.IsAbs(build) {
		return build
	}
	return filepath.Join(b.src, build)
}

// build runs docker build. withBase hands an agent Dockerfile the base image
// (ARG BASE); the bb Dockerfile has no such argument, and passing one only
// makes Docker warn. load copies the result into msb.
func (b *imageBuilder) build(image, dir string, withBase, load bool) error {
	fmt.Fprintf(b.out, "box: собираю %s\n", image)
	args := []string{"build", "-t", image}
	if withBase {
		args = append(args, "--build-arg", "BASE="+baseImage)
	}
	cmd := exec.Command(b.docker, append(args, dir)...)
	cmd.Stdout, cmd.Stderr = b.out, b.out
	if err := cmd.Run(); err != nil {
		return err
	}
	if !load {
		return nil
	}
	tar := filepath.Join(b.src, strings.NewReplacer("/", "_", ":", "_").Replace(image)+".tar")
	if out, err := exec.Command(b.docker, "save", "-o", tar, image).CombinedOutput(); err != nil {
		return fmt.Errorf("docker save %s: %v: %s", image, err, out)
	}
	if out, err := exec.Command(b.msb, "load", "-i", tar).CombinedOutput(); err != nil {
		return fmt.Errorf("msb load %s: %v: %s", image, err, out)
	}
	fmt.Fprintf(b.out, "box: %s загружен в microsandbox\n", image)
	return nil
}

func (b *imageBuilder) dockerHas(image string) bool {
	return exec.Command(b.docker, "image", "inspect", image).Run() == nil
}

// buildMachine generates the machine Dockerfile from the images of
// machine.agents, which must already be in Docker, and builds it.
func (b *imageBuilder) buildMachine(cfg *config.Config) error {
	baseEnv, err := b.imageEnv(baseImage)
	if err != nil {
		return err
	}
	var agents []images.MachineAgent
	for _, name := range cfg.Machine.Agents {
		img := cfg.Agents[name].Image
		env, err := b.imageEnv(img)
		if err != nil {
			return fmt.Errorf("образ машины собирается из образов machine.agents, а образа %s (агент %s) нет в Docker: %w", img, name, err)
		}
		agents = append(agents, images.MachineAgent{Name: name, Image: img, Env: env})
	}
	dockerfile, err := images.MachineDockerfile(baseImage, baseEnv, agents)
	if err != nil {
		return err
	}
	dir := b.dir(images.Machine)
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), dockerfile, 0o644); err != nil {
		return err
	}
	return b.build(cfg.Machine.Image, dir, false, true)
}

// imageEnv is the environment of a Docker image (KEY=value).
func (b *imageBuilder) imageEnv(image string) ([]string, error) {
	out, err := exec.Command(b.docker, "image", "inspect", "--format", "{{json .Config.Env}}", image).Output()
	if err != nil {
		return nil, fmt.Errorf("docker image inspect %s: %w", image, err)
	}
	var env []string
	if err := json.Unmarshal(out, &env); err != nil {
		return nil, fmt.Errorf("docker image inspect %s: %w", image, err)
	}
	return env, nil
}

// imageHash identifies what an image is built from: the embedded sources, and
// for the bb machine also its agents, whose Dockerfile box generates from them.
func imageHash(cfg *config.Config, image string) string {
	if image != cfg.Machine.Image {
		return images.Hash()
	}
	h := sha256.New()
	h.Write([]byte(images.Hash()))
	for _, name := range cfg.Machine.Agents {
		h.Write([]byte("\x00" + name + "=" + cfg.Agents[name].Image))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// builtImages reads the stamp: what each image was built from, one
// "<image> <hash>" line per image. Images are built one by one, on demand,
// so each has its own.
func builtImages() map[string]string {
	data, _ := os.ReadFile(imagesStamp())
	m := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			m[f[0]] = f[1]
		}
	}
	return m
}

// markImagesBuilt records that the images are from this box's sources.
func markImagesBuilt(cfg *config.Config, imgs ...string) error {
	m := builtImages()
	for _, img := range imgs {
		m[img] = imageHash(cfg, img)
	}
	var b strings.Builder
	for _, img := range slices.Sorted(maps.Keys(m)) {
		fmt.Fprintf(&b, "%s %s\n", img, m[img])
	}
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return err
	}
	return writeFileAtomic(imagesStamp(), []byte(b.String()))
}

func sortedAgentNames(cfg *config.Config) []string {
	names := agentNames(cfg)
	sort.Strings(names)
	return names
}

func imagesStamp() string { return filepath.Join(stateDir(), "images-hash") }

// staleImage reports whether the image was built from other sources than this
// box carries (or, for the bb machine, for other machine.agents). An old image lacks
// newer hooks and scripts (the box-services hook, fixes in box-task), and
// nothing else would say so: the agent simply does not learn about its services.
func staleImage(cfg *config.Config, image string) bool {
	h, ok := builtImages()[image]
	return !ok || h != imageHash(cfg, image)
}

// staleLoaded lists the images msb has that are stale.
func staleLoaded(cfg *config.Config) []string {
	agents, machine, err := loadedImages(cfg)
	if err != nil {
		return nil
	}
	var out []string
	for _, n := range agents {
		if staleImage(cfg, cfg.Agents[n].Image) {
			out = append(out, cfg.Agents[n].Image)
		}
	}
	if machine && staleImage(cfg, cfg.Machine.Image) {
		out = append(out, cfg.Machine.Image)
	}
	return out
}

// warnStaleImage warns about the image a session is about to use. One that msb
// does not have yet is built from these sources right before the start.
func warnStaleImage(cfg *config.Config, image string) {
	if ok, err := imageLoaded(image); err == nil && ok && staleImage(cfg, image) {
		fmt.Fprintf(os.Stderr, "box: образ %s собран другой версией box и может работать не так, как описано: box images build\n", image)
	}
}

func extract(dst string) error {
	return fs.WalkDir(images.FS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := images.FS.ReadFile(path)
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if !strings.Contains(filepath.Base(path), ".") && filepath.Base(path) != "Dockerfile" {
			mode = 0o755 // box-entry, box-task, git-credential-box
		}
		out := filepath.Join(dst, path)
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		return os.WriteFile(out, data, mode)
	})
}

// kvmAccess reports whether microsandbox can start a VM on Linux: it needs
// /dev/kvm open for reading and writing. Opening the device creates nothing.
func kvmAccess(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	switch {
	case err == nil:
		return f.Close()
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("нет %s: нужен Linux с KVM (на облачной VM — с вложенной виртуализацией)", path)
	case errors.Is(err, fs.ErrPermission):
		return fmt.Errorf("нет доступа к %s: добавьте себя в группу kvm (sudo usermod -aG kvm $USER) и войдите заново", path)
	}
	return err
}

// doctor checks that every protection is in place on this machine.
func doctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	netOnly := fs.Bool("net", false, "проверить только сеть: DNS, корпоративный CA, прокси правил и недавние блокировки")
	pos, err := parseFlags(fs, args, -1)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return errors.New("использование: box doctor [--net]")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	failed := 0
	check := func(name string, err error) {
		if err != nil {
			failed++
			fmt.Printf("  ✗ %-28s %v\n", name, err)
			return
		}
		fmt.Printf("  ✓ %s\n", name)
	}
	if *netOnly {
		return doctorNet(cfg, check, &failed)
	}

	_, err = sandbox.Msb()
	check("microsandbox", err)
	if err == nil {
		v, verr := sandbox.InstalledMsbVersion()
		if verr == nil {
			verr = sandbox.CheckMsbVersion(v)
		}
		check("версия microsandbox "+sandbox.MsbVersion, verr)
		check("файлы microsandbox (sha256 msb и libkrunfw)", sandbox.CheckMsbFiles())
	}
	if runtime.GOOS == "linux" {
		check("доступ к /dev/kvm", kvmAccess("/dev/kvm"))
		check("хранилище секретов", keychain.Available())
	}
	check("DNS-резолвер", dns.Check(cfg))
	for _, ca := range upstreamCAs(cfg, slices.Sorted(maps.Keys(cfg.Services))) {
		check("корпоративный CA "+ca.path, caCheck(ca))
	}

	// Only what is in use: an agent nobody runs needs neither an image nor a login.
	loaded, hasMachine, _ := loadedImages(cfg)
	used, unused := agentsInUse(cfg, loaded)
	if err == nil {
		for _, name := range used {
			if !slices.Contains(loaded, name) {
				fmt.Printf("  - %-28s нет образа: соберётся при первом запуске (или box images build %s)\n", "образ агента "+name, name)
				continue
			}
			check("образ агента "+name, nil)
		}
		if hasMachine {
			check("образ машин", nil)
			if started, perr := machinePolicyCheck(cfg); started || perr != nil {
				check("прокси правил машин", perr)
			}
		}
		var stale error
		if old := staleLoaded(cfg); len(old) > 0 {
			stale = fmt.Errorf("%s собраны другой версией box или под другие machine.agents: box images build", strings.Join(old, ", "))
		}
		check("образы актуальны", stale)
	}
	if len(unused) > 0 {
		fmt.Printf("  - %-28s %s — подключить: box setup\n", "не подключены", strings.Join(unused, ", "))
	}

	if data, err := os.ReadFile(config.ProfilePath()); err == nil {
		p, err := parseProfile(data)
		check("профиль: "+p.role, err)
	} else {
		fmt.Printf("  - %-28s не выбран: только публичные сервисы (box setup)\n", "профиль")
	}

	llms := cfg.LLMServices()
	usedLLM := map[string]bool{}
	for _, name := range used {
		a := cfg.Agents[name]
		usedLLM[a.LLM] = true
		for _, p := range a.Providers {
			usedLLM[p] = true
		}
	}
	for _, sec := range secretsOf(cfg) {
		// A secret of an agent not in use (its LLM, its providers) is not missing.
		if !slices.ContainsFunc(sec.services, func(s string) bool { return !llms[s] || usedLLM[s] }) {
			continue
		}
		label := "секрет " + sec.name + " (" + strings.Join(sec.services, ", ") + ")"
		// Not run here: the command may ask for a login (op, vault) or issue a
		// token for nothing. That it is installed is what can be checked.
		if svc := cfg.Services[sec.services[0]]; !svc.InKeychain() && len(svc.TokenCommand) > 0 {
			_, err := exec.LookPath(svc.TokenCommand[0])
			if err != nil {
				err = fmt.Errorf("нет команды %s для токена (token_command)", svc.TokenCommand[0])
			}
			check(label+": от команды "+svc.TokenCommand[0], err)
			continue
		}
		_, err := keychain.Get(sec.name)
		if errors.Is(err, keychain.ErrNotFound) {
			fmt.Printf("  - %-28s нет токена (box login %s)\n", "секрет "+sec.name, sec.name)
			continue
		}
		check(label, err)
	}

	if cfg.Task.CheckTarget() != nil {
		fmt.Printf("  - %-28s куда пушить ветку, спросит первый box task в терминале\n", "форки box task")
	} else {
		check("форки box task: "+cmp.Or(cfg.Task.ForkNamespace, "push в сам проект"), nil)
	}

	// Running VMs keep the tokens they started with: one that runs out soon
	// breaks them, and only a restart gives them a new one.
	busy := err == nil && otherSessionsRunning()
	now := time.Now()
	for _, n := range slices.Sorted(maps.Keys(cfg.Services)) {
		svc := cfg.Services[n]
		if svc.Rotate != "gitlab-pat" || svc.Secret == "" {
			continue
		}
		token, kerr := keychain.Get(svc.Secret)
		if kerr != nil {
			continue
		}
		check(patCheck(gitlabClient(cfg, svc), svc, token, busy, now))
		check("GitLab: учётка агента не может мержить сама", agentAccess(cfg, svc, token))
	}
	seen := map[string]bool{}
	for _, n := range slices.Sorted(maps.Keys(cfg.Services)) {
		svc := cfg.Services[n]
		if svc.Auth == "" || svc.Secret == "" || seen[svc.Secret] {
			continue
		}
		seen[svc.Secret] = true
		if name, ok, lerr := loginCheck(svc, kcStore{}, busy, now); ok {
			check(name, lerr)
		}
	}

	if err == nil {
		name := "песочница: заглушка и allowlist"
		if probeEnv(cfg) == "" {
			name = "песочница: allowlist (у LLM агента " + cfg.DefaultAgent + " нет секрета — заглушку не проверить)"
		}
		check(name, probeSandbox(cfg))
	}
	if failed > 0 {
		return fmt.Errorf("проверок не пройдено: %d", failed)
	}
	fmt.Println("box: всё в порядке")
	return nil
}

func doctorNet(cfg *config.Config, check func(string, error), failed *int) error {
	check("DNS-резолвер", dns.Check(cfg))
	for _, ca := range upstreamCAs(cfg, slices.Sorted(maps.Keys(cfg.Services))) {
		check("корпоративный CA "+ca.path, caCheck(ca))
	}
	if started, perr := machinePolicyCheck(cfg); started || perr != nil {
		check("прокси правил машин", perr)
	}
	if hosts := recentDeniedDNS(dns.LogPath(), 64<<10); len(hosts) > 0 {
		fmt.Printf("  - %-28s %s (подробнее: box logs --dns)\n", "недавние отказы DNS", strings.Join(hosts, ", "))
	}
	if lines := recentPolicyBlocks(policyLogPath(), 5); len(lines) > 0 {
		fmt.Printf("  - %-28s %d записей (подробнее: box logs --policy):\n", "недавние блокировки policy", len(lines))
		for _, l := range lines {
			fmt.Printf("      %s\n", l)
		}
	}
	if *failed > 0 {
		return fmt.Errorf("проверок не пройдено: %d", *failed)
	}
	fmt.Println("box: сеть в порядке")
	return nil
}

func recentDeniedDNS(path string, tailBytes int64) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if fi, err := f.Stat(); err == nil && fi.Size() > tailBytes {
		_, _ = f.Seek(-tailBytes, io.SeekEnd)
	}
	return deniedHosts(f)
}

func recentPolicyBlocks(path string, limit int) []string {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) > limit {
		lines = lines[len(lines)-limit:]
	}
	return lines
}

// agentAccess checks the promise "merging stays with a human". It rests on the
// rights of the agent's GitLab account, not on box: an account that is
// Maintainer somewhere can merge its own MR there.
func agentAccess(cfg *config.Config, svc config.Service, token string) error {
	projects, admin, err := gitlab.MergeRights(gitlabClient(cfg, svc), svc.Host, token, cfg.Task.ForkNamespace)
	switch {
	case err != nil:
		return fmt.Errorf("не удалось проверить: %v", err)
	case admin:
		return errors.New("учётка агента — администратор GitLab: ей доступно всё")
	case len(projects) > 0:
		return fmt.Errorf("учётка агента — Maintainer или Owner в проектах: %s. Там агент может слить свой MR сам; по ADR-002 ей нужна роль Reporter, push — в форк", strings.Join(projects, ", "))
	}
	return nil
}

// agentsInUse splits the agents into those in use and the rest. In use: the
// default agent, one whose image is built (it ran, or box setup chose it) and
// one with a login of its own. A login shared with another agent (pi and Claude
// Code share the Claude subscription) says nothing about which of them runs.
func agentsInUse(cfg *config.Config, loaded []string) (used, unused []string) {
	bySecret := map[string]int{}
	for _, a := range cfg.Agents {
		if s := cfg.Services[a.LLM].Secret; s != "" {
			bySecret[s]++
		}
	}
	for _, name := range sortedAgentNames(cfg) {
		svc := cfg.Services[cfg.Agents[name].LLM]
		own := false
		if svc.Secret != "" && bySecret[svc.Secret] == 1 {
			ok, err := hasToken(svc)
			own = err == nil && ok
		}
		if name == cfg.DefaultAgent || slices.Contains(loaded, name) || own {
			used = append(used, name)
		} else {
			unused = append(unused, name)
		}
	}
	return used, unused
}

type secretUse struct {
	name     string
	services []string
}

// secretsOf lists each Keychain secret once, in a stable order, with the
// services that use it (anthropic and anthropic-pi share "claude").
func secretsOf(cfg *config.Config) []secretUse {
	names := make([]string, 0, len(cfg.Services))
	for n := range cfg.Services {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []secretUse
	idx := map[string]int{}
	for _, n := range names {
		sec := cfg.Services[n].Secret
		if sec == "" {
			continue
		}
		i, ok := idx[sec]
		if !ok {
			i = len(out)
			idx[sec] = i
			out = append(out, secretUse{name: sec})
		}
		out[i].services = append(out[i].services, n)
	}
	return out
}

const doctorSecret = "box-doctor-real-value"

// doctorSecrets stands in for the Keychain during the probe. A service may cut
// a prefix off its secret (pi's subscription token, strip_prefix): the fake
// value must carry it, or building the session fails before the VM starts.
func doctorSecrets(cfg *config.Config) sandbox.Secrets {
	return func(secret string) (string, error) {
		for _, svc := range cfg.Services {
			if svc.Secret == secret && svc.StripPrefix != "" {
				return svc.StripPrefix + doctorSecret, nil
			}
		}
		return doctorSecret, nil
	}
}

// probeAuthEnv stands in for the variables the default agent's login scheme
// would hand the VM (Codex: its account claims), as doctorSecrets does for the secret.
func probeAuthEnv(cfg *config.Config) []string {
	llm := cfg.Services[cfg.Agents[cfg.DefaultAgent].LLM]
	if llm.Auth == "" {
		return nil
	}
	d, err := auth.Get(llm.Auth)
	if err != nil {
		return nil
	}
	var env []string
	for _, name := range d.VMEnv {
		env = append(env, name+"=box-doctor-stand-in")
	}
	return env
}

// probeSandbox starts a throwaway VM in ask mode with a fake secret and checks
// that the VM sees only a placeholder and cannot reach hosts outside the allowlist.
func probeSandbox(cfg *config.Config) error {
	dir, err := os.MkdirTemp("", "box-doctor-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	agent := cfg.Agents[cfg.DefaultAgent]
	env := probeEnv(cfg)
	plan, err := sandbox.Build(cfg, sandbox.Session{Mode: "untrusted", Agent: cfg.DefaultAgent, Workdir: dir, Env: probeAuthEnv(cfg)}, doctorSecrets(cfg))
	if err != nil {
		return err
	}
	// Replace the agent command with a probe.
	args := append(plan.Args[:len(plan.Args)-len(agent.Command)], "sh", "-c", probeScript(env))
	msb, _ := sandbox.Msb()
	cmd := exec.Command(msb, args...)
	cmd.Env = append(os.Environ(), plan.Env...)
	out, err := cmd.CombinedOutput()
	plan.Remove()
	return probeVerdict(string(out), env, err)
}

// probeEnv is the variable of the default agent's LLM secret, the only secret
// an ask session gets. It is "" for an LLM without a secret (a local model):
// such a VM has no placeholder to check, only the allowlist.
func probeEnv(cfg *config.Config) string {
	llm := cfg.Services[cfg.Agents[cfg.DefaultAgent].LLM]
	if llm.Secret == "" {
		return ""
	}
	return llm.Env
}

// probeScript is what the probe VM runs instead of the agent.
func probeScript(env string) string {
	allowlist := `curl -s -m 5 -o /dev/null https://example.com && echo OPEN || echo BLOCKED`
	if env == "" {
		return allowlist
	}
	return fmt.Sprintf(`v=$(printenv %s); case "$v" in *`+doctorSecret+`*) echo LEAK;; '$MSB_'*) echo PLACEHOLDER;; *) echo "UNKNOWN:$v";; esac
`, env) + allowlist
}

// probeVerdict reads the probe's output; env is as for probeScript.
func probeVerdict(out, env string, runErr error) error {
	switch {
	case strings.Contains(out, "LEAK"):
		return errors.New("настоящий секрет виден внутри VM")
	case env != "" && !strings.Contains(out, "PLACEHOLDER"):
		return fmt.Errorf("в VM нет заглушки: %s", strings.TrimSpace(out))
	case strings.Contains(out, "OPEN"):
		return errors.New("VM достучалась до хоста вне allowlist")
	case runErr != nil:
		return fmt.Errorf("%v: %s", runErr, strings.TrimSpace(out))
	case !strings.Contains(out, "BLOCKED"):
		return fmt.Errorf("проба не дошла до проверки allowlist: %s", strings.TrimSpace(out))
	}
	return nil
}
