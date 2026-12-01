package main

import (
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"

	"box/internal/config"
	"box/internal/sandbox"
)

// dryRun prints what a session would get, without a VM, a token or a prompt:
// the one place to see how the profile, box.yaml, box service and box project
// add up for this folder.
func dryRun(w io.Writer, cfg *config.Config, s sandbox.Session, p *profile) error {
	names, err := sandbox.SessionServices(cfg, s)
	if err != nil {
		return err
	}
	mode := cfg.Modes[s.Mode]
	dir, _ := filepath.Abs(s.Workdir)
	fmt.Fprintf(w, "режим:     %s\n", s.Mode)
	fmt.Fprintf(w, "агент:     %s  [%s]\n", s.Agent, agentLayer(cfg, s, p))
	switch {
	case s.Repo != "":
		fmt.Fprintf(w, "репо:      %s (клон в VM)\n", s.Repo)
	case mode.Mount == "rw":
		fmt.Fprintf(w, "папка:     %s (запись; .git только на чтение)\n", dir)
	case mode.Mount == "ro":
		fmt.Fprintf(w, "папка:     %s (только чтение)\n", dir)
	}
	if p != nil {
		fmt.Fprintf(w, "настройки папки: %s (box project)\n", p.file)
	}
	for _, m := range s.Mounts {
		access := "только чтение"
		if m.RW {
			access = "запись"
		}
		fmt.Fprintf(w, "ещё папка: %s → %s (%s)\n", m.Host, m.Guest, access)
	}
	for _, port := range s.Ports {
		fmt.Fprintf(w, "порт:      127.0.0.1:%d → %d в VM (сервис в VM должен слушать 0.0.0.0, не 127.0.0.1)\n", port.Host, port.Guest)
	}
	if s.Docker {
		layer := "флаг --docker"
		if p != nil && p.Docker {
			layer = layerOfProfile(p)
		}
		fmt.Fprintf(w, "docker:    да  [%s]\n", layer)
	}
	if s.CPUs != 0 {
		fmt.Fprintf(w, "процессоры: %d  [%s]\n", s.CPUs, resourceLayer(p, p != nil && p.Resources.CPUs == s.CPUs, "флаг --cpus"))
	}
	if s.Memory != "" {
		fmt.Fprintf(w, "память:    %s  [%s]\n", s.Memory, resourceLayer(p, p != nil && p.Resources.Memory == s.Memory, "флаг --memory"))
	}
	llm := cfg.LLMServices()
	fmt.Fprintln(w, "сеть:")
	for _, name := range names {
		svc := cfg.Services[name]
		var notes []string
		switch {
		case llm[name]:
			notes = append(notes, "LLM агента")
		case mode.ReadOnly:
			notes = append(notes, "только чтение")
		}
		if svc.Secret != "" {
			notes = append(notes, "токен "+svc.Secret+" (в VM заглушка)")
		}
		note := ""
		if len(notes) > 0 {
			note = "  " + strings.Join(notes, ", ")
		}
		layer := serviceLayer(cfg, name)
		if p != nil && slices.Contains(p.Services, name) {
			layer += ", включён " + layerOfProfile(p)
		}
		fmt.Fprintf(w, "  %-18s %s%s  [%s]\n", name, svc.Host, note, layer)
	}
	if on := cfg.ToolchainsOn(names); len(on) > 0 {
		fmt.Fprintf(w, "пакеты:    %s\n", strings.Join(on, ", "))
	}
	fmt.Fprintln(w, "остальные хосты закрыты")
	// box ask gets the services of box; --untrusted is meant to stay without any.
	if s.Mode == "box" || s.Mode == "task" {
		fmt.Fprintln(w, "включить сервис здесь: box service enable <имя> --mode "+s.Mode+"; только в этой папке: box project")
	}
	return nil
}

// layerOfProfile names a project profile as it is written on disk.
func layerOfProfile(p *profile) string { return "projects/" + filepath.Base(p.file) }

func resourceLayer(p *profile, fromProfile bool, flag string) string {
	if fromProfile {
		return layerOfProfile(p)
	}
	return flag
}

// configLayer names a config file relative to ~/.config/box: box.yaml,
// box.d/00-profile.yaml.
func configLayer(file string) string {
	if rel, err := filepath.Rel(config.Dir(), file); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	return tilde(file)
}

// serviceLayer is the file that last defined or changed a service.
func serviceLayer(cfg *config.Config, name string) string {
	if file, ok := cfg.ServiceFrom[name]; ok {
		return configLayer(file)
	}
	return "встроен в box"
}

// agentLayer says where the session's agent comes from: the project profile,
// default_agent (the file that set it) or, otherwise, a flag.
func agentLayer(cfg *config.Config, s sandbox.Session, p *profile) string {
	switch {
	case p != nil && p.Agent == s.Agent:
		return layerOfProfile(p)
	case s.Agent == cfg.DefaultAgent:
		if n := len(cfg.DefaultAgentFrom); n > 0 {
			return "default_agent в " + configLayer(cfg.DefaultAgentFrom[n-1])
		}
		return "default_agent, встроен в box"
	}
	return "флаг --agent"
}
