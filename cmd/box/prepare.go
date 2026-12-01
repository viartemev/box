package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"box/internal/auth"
	"box/internal/config"
	"box/internal/dns"
	"box/internal/keychain"
	"box/internal/sandbox"
)

// prepareInteractive does the parts of session setup that need a terminal:
// asking for a missing agent login and building a missing image. Background
// runs call this once in the terminal before spawning children, so the child
// runs only per-session runtime setup without repeating DNS, token rotation or
// auth commands.
func prepareInteractive(cfg *config.Config, agent string) error {
	a, ok := cfg.Agents[agent]
	if !ok {
		return fmt.Errorf("нет агента %q (есть: %s)", agent, strings.Join(sortedAgentNames(cfg), ", "))
	}
	warnStaleImage(cfg, a.Image)
	if err := ensureLogin(cfg, agent); err != nil {
		return err
	}
	return ensureImage(cfg, agent)
}

// prepare gets everything a session needs on the host: the resolver, fresh
// tokens, a login and an image for the agent. It returns the secret resolver
// for sandbox.Build: Keychain values, or what an auth driver hands out.
// Arguments are checked before it (sandbox.Check): it is slow and has effects.
func prepare(cfg *config.Config, s *sandbox.Session) (sandbox.Secrets, error) {
	if !s.Detach {
		if err := prepareInteractive(cfg, s.Agent); err != nil {
			return nil, err
		}
	}
	return prepareRuntime(cfg, s)
}

// prepareRuntime gets the per-session runtime prerequisites on the host:
// DNS resolver, GitLab token rotation, environment warnings and auth secrets.
func prepareRuntime(cfg *config.Config, s *sandbox.Session) (sandbox.Secrets, error) {
	if err := dns.EnsureCurrent(cfg); err != nil {
		return nil, fmt.Errorf("DNS-резолвер: %w (box setup)", err)
	}
	rotateGitLab(cfg)
	a, ok := cfg.Agents[s.Agent]
	if !ok {
		return nil, fmt.Errorf("нет агента %q (есть: %s)", s.Agent, strings.Join(sortedAgentNames(cfg), ", "))
	}
	names, err := sandbox.SessionServices(cfg, *s)
	if err != nil {
		return nil, err
	}
	warnEnvironment(cfg, names)
	return authSecrets(cfg, names, a.Requires, &s.Env, kcStore{})
}

// authSecrets runs the auth drivers of the given services (a ChatGPT login is
// refreshed on the host, a token command runs) and returns the secret
// resolver. Driver variables go to vmEnv. A service that is not required is
// skipped when it has no login or its command fails.
func authSecrets(cfg *config.Config, names []string, required func(string) bool, vmEnv *[]string, store auth.Store) (sandbox.Secrets, error) {
	issued := map[string]string{}
	// Secrets of keyless schemes are never looked up in the Keychain: an entry
	// left there under the same name is not this service's token.
	keyless := map[string]bool{}
	for _, name := range names {
		svc := cfg.Services[name]
		if svc.Auth == "" || svc.Secret == "" {
			continue
		}
		if _, ok := keyless[svc.Secret]; ok {
			continue // one run per secret, even if it failed
		}
		d, err := auth.Get(svc.Auth)
		if err != nil {
			return nil, err
		}
		keyless[svc.Secret] = d.Keyless
		value, env, err := d.Session(store, svc.Secret, auth.Params{Command: svc.TokenCommand}, time.Now())
		switch {
		case errors.Is(err, keychain.ErrNotFound) && !required(name):
			continue
		case errors.Is(err, keychain.ErrNotFound):
			return nil, fmt.Errorf("нет входа %s: box login %s", svc.Secret, svc.Secret)
		case err != nil && d.Keyless && !required(name):
			// The session goes on without the service, as with a missing Keychain token.
			fmt.Fprintf(os.Stderr, "box: предупреждение: токен %s не получен: %v\n", svc.Secret, err)
			continue
		case err != nil:
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		issued[svc.Secret] = value
		*vmEnv = append(*vmEnv, env...)
	}
	return func(name string) (string, error) {
		if v, ok := issued[name]; ok {
			return v, nil
		}
		if keyless[name] {
			return "", keychain.ErrNotFound
		}
		return store.Get(name)
	}, nil
}

// goCache gives the session a Go cache volume if it can fetch Go modules. The
// returned function frees the volume; call it after the sandbox is gone.
func goCache(cfg *config.Config, s *sandbox.Session) (release func()) {
	names, err := sandbox.SessionServices(cfg, *s)
	if err != nil || !cfg.GoEnabled(names) {
		return func() {}
	}
	name, release, err := sandbox.AcquireGoCache(stateDir(), cfg.Go.CacheVolumes)
	switch {
	case err != nil:
		fmt.Fprintln(os.Stderr, "box: предупреждение: кеш Go:", err)
	case name == "" && cfg.Go.CacheVolumes > 0:
		fmt.Fprintf(os.Stderr, "box: все тома кеша Go (%d) заняты другими сессиями — Go соберёт без кеша (go.cache_volumes)\n", cfg.Go.CacheVolumes)
	}
	s.GoCache = name
	return release
}

// toolchainCaches gives the session a cache volume for every toolchain that is
// on in it and has a cache. Ask sessions get none: they leave nothing behind
// for the next session. The returned function frees the volumes.
func toolchainCaches(cfg *config.Config, s *sandbox.Session) (release func()) {
	var releases []func()
	release = func() {
		for _, r := range releases {
			r()
		}
	}
	names, err := sandbox.SessionServices(cfg, *s)
	if err != nil || s.Mode == "untrusted" {
		return release
	}
	for _, tc := range cfg.ToolchainsOn(names) {
		n := cfg.Toolchains[tc].Volumes()
		name, r, err := sandbox.AcquireCache(stateDir(), sandbox.ToolchainCachePrefix(tc), n)
		switch {
		case err != nil:
			fmt.Fprintf(os.Stderr, "box: предупреждение: кеш %s: %v\n", tc, err)
		case name == "" && n > 0:
			fmt.Fprintf(os.Stderr, "box: все тома кеша %[1]s (%[2]d) заняты другими сессиями — %[1]s без кеша (toolchains.%[1]s.cache_volumes)\n", tc, n)
		case name != "":
			if s.ToolchainCaches == nil {
				s.ToolchainCaches = map[string]string{}
			}
			s.ToolchainCaches[tc] = name
		}
		releases = append(releases, r)
	}
	return release
}

func otherSessionsRunning() bool {
	msb, err := sandbox.Msb()
	if err != nil {
		return false
	}
	st, err := sandboxStatuses(msb)
	if err != nil {
		return true // unknown: don't revoke a token someone may be using
	}
	// bb machines (box-machine-*) count: they hold the token too. A VM still
	// booting is not in `msb ls --running`, but it already has the token.
	return len(activeSandboxes(st, func(name string) bool { return strings.HasPrefix(name, "box-") })) > 0
}
