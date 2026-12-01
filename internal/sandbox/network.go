package sandbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"box/internal/config"
	"box/internal/keychain"
	"box/internal/policy"
)

// PolicyHosts returns the rules of the given services by host. Services that
// share a host (anthropic, anthropic-pi) share its rules too. readOnly
// (modes.<имя>.read_only) makes every service but the agents' LLMs read-only.
func PolicyHosts(cfg *config.Config, names []string, readOnly bool) (map[string]policy.Host, error) {
	hosts := map[string]policy.Host{}
	llm := cfg.LLMServices()
	for _, name := range dedupStrings(names) {
		svc := cfg.Services[name]
		ro := readOnly && !llm[name] && svc.TCPPort() == 443
		if !svc.HasRules() && !ro {
			continue
		}
		allow, err := policy.ParseRules(svc.Allow)
		if err != nil {
			return nil, fmt.Errorf("services.%s.allow: %w", name, err)
		}
		deny, err := policy.ParseRules(svc.Deny)
		if err != nil {
			return nil, fmt.Errorf("services.%s.deny: %w", name, err)
		}
		// The also hosts are the same service under other names (a CDN, an API
		// host): a rule left off them would be one request away.
		for _, host := range svc.Hosts() {
			host = strings.ToLower(host)
			h := hosts[host]
			if h.Service != "" {
				h.Service += ","
			}
			h.Service += name
			h.Allow = append(h.Allow, allow...)
			h.Deny = append(h.Deny, deny...)
			h.ReadOnly = h.ReadOnly || ro
			if h.UpstreamCA == "" {
				h.UpstreamCA = svc.UpstreamCA
			}
			hosts[host] = h
		}
	}
	return hosts, nil
}

// network returns msb flags for the allowlist, TLS interception, DNS and
// secrets of the given services, plus the real secret values for msb's
// environment. required reports services whose missing secret is an error.
// With proxy, every connection goes through box's rules proxy, and msb trusts
// the proxy's CA for the hosts with rules instead of their own CA.
func network(cfg *config.Config, cpus int, memory string, names []string, mode config.Mode, secrets Secrets, required func(string) bool, proxy *PolicyProxy) ([]string, []string, error) {
	args := []string{
		"-c", fmt.Sprint(cpus),
		"-m", memory,
		"--no-net",
		"--net-rule", "allow@dns",
		"--dns-nameserver", cfg.DNS.Listen,
		"--tls-intercept",
	}
	var env []string
	var visible []AgentService
	hidden := cfg.LLMServices()
	corp := false
	hasSecrets := false
	// A chat agent may have several model routes. A missing token for one of
	// them is not worth a warning when another is set up, and the secret's name
	// (claude, shared with Claude Code) says nothing about whose route it is.
	llmRoute := false
	type missingToken struct{ secret, host, service string }
	var missing []missingToken
	warned := map[string]bool{} // services sharing a secret and host (anthropic, anthropic-pi) warn once
	ruled := map[string]bool{}
	if proxy != nil {
		hosts, err := PolicyHosts(cfg, names, mode.ReadOnly)
		if err != nil {
			return nil, nil, err
		}
		for _, host := range slices.Sorted(maps.Keys(hosts)) {
			ruled[host] = true
			// The proxy checks the real server with the service's own CA.
			args = append(args, "--tls-upstream-ca-cert-for", host+"="+proxy.CACert)
		}
		args = append(args,
			"--proxy", "http://"+proxy.Addr,
			"--http-connect-username", policy.User,
			"--http-connect-password-env", PolicyPasswordEnv)
		env = append(env, PolicyPasswordEnv+"="+proxy.Password)
	}
	for _, name := range names {
		svc := cfg.Services[name]
		// A missing CA file does not stop the session, which may not need that
		// host: msb then checks it against the system roots, so TLS to it fails
		// rather than goes unchecked, and box warns about the file before the
		// start (warnEnvironment in cmd/box). The rules proxy names the file in
		// its answer.
		ca := svc.UpstreamCA
		if _, err := os.Stat(ca); ca != "" && err != nil {
			ca = ""
		}
		// The also hosts are let through like the host, behind the same CA, but the
		// secret below is bound to the host alone.
		for _, host := range svc.Hosts() {
			args = append(args, "--net-rule", fmt.Sprintf("allow@%s:tcp:%d", host, svc.TCPPort()))
			if ca != "" && !ruled[host] {
				args = append(args, "--tls-upstream-ca-cert-for", host+"="+ca)
			}
		}
		if svc.DNS == "corp" {
			corp = true
		}
		if svc.Secret == "" {
			continue
		}
		value, err := secrets(svc.Secret)
		if err != nil {
			if errors.Is(err, keychain.ErrNotFound) && !required(name) {
				// The session can work without this service; the agent just won't be authorized there.
				if key := svc.Secret + "@" + svc.Host; !warned[key] {
					warned[key] = true
					missing = append(missing, missingToken{svc.Secret, svc.Host, name})
				}
				continue
			}
			if errors.Is(err, keychain.ErrNotFound) {
				return nil, nil, fmt.Errorf("нет входа %s: box login %s", svc.Secret, svc.Secret)
			}
			return nil, nil, err
		}
		if svc.StripPrefix != "" {
			trimmed, ok := strings.CutPrefix(value, svc.StripPrefix)
			if !ok {
				return nil, nil, fmt.Errorf("секрет %s не начинается с %s", svc.Secret, svc.StripPrefix)
			}
			value = trimmed
		}
		hasSecrets = true
		if hidden[name] {
			llmRoute = true
		}
		if !hidden[name] {
			visible = append(visible, AgentService{
				Name: name, Host: svc.Host, Env: svc.Env, User: svc.User, UserEnv: svc.UserEnv(),
				Description: svc.Description, Use: svc.AuthExample(),
			})
		}
		args = append(args, "--secret",
			fmt.Sprintf("%s:headers=[%s]@%s", svc.Env, strings.Join(svc.Headers, ","), svc.Host))
		env = append(env, svc.Env+"="+value)
		for k, tmpl := range svc.Expose {
			args = append(args, "-e", k+"="+strings.ReplaceAll(tmpl, "{placeholder}", svc.Placeholder()))
		}
		if u := svc.UserEnv(); u != "" {
			args = append(args, "-e", u+"="+svc.User)
		}
	}
	// Said here, not in the loop: whether the agent has another model route is
	// known only after every service was looked at.
	for _, m := range missing {
		if hidden[m.service] && llmRoute {
			continue
		}
		fmt.Fprintf(os.Stderr, "box: нет секрета %s — %s будет без авторизации (сервис %s)\n", m.secret, m.host, m.service)
	}
	// expose puts a template into the VM as it is, with only the placeholder
	// filled in: a real value written into it would reach the agent.
	for _, name := range names {
		expose := cfg.Services[name].Expose
		for _, k := range slices.Sorted(maps.Keys(expose)) {
			if containsSecret(expose[k], env) {
				return nil, nil, fmt.Errorf("services.%s.expose.%s: настоящий секрет — в VM значение попадает как есть, вместо него пишите {placeholder}", name, k)
			}
		}
	}
	if corp {
		// Internal hosts resolve to 10.x, which msb drops by default; the allowlist still applies.
		// The flag is session-wide: msb 0.7.14 has no per-host form, so public
		// hosts of the session lose the protection too. Only the allowlisted
		// names resolve at all (box's resolver), so a rebinding answer takes
		// control of one of those names' DNS.
		args = append(args, "--no-dns-rebind-protection")
	}
	if hasSecrets {
		args = append(args, "--secret-violation-action", mode.OnViolation)
	}
	if len(visible) > 0 {
		data, err := json.Marshal(visible)
		if err != nil {
			return nil, nil, err
		}
		args = append(args, "-e", "BOX_SERVICES="+string(data))
	}
	return args, env, nil
}

// refuseSecrets refuses VM variables ("KEY=value", passed by the caller: Codex
// claims, bb's settings) that hold a real secret of the session: the agent
// reads them in the VM as they are.
func refuseSecrets(secretEnv, vmEnv []string) error {
	for _, e := range vmEnv {
		if containsSecret(e, secretEnv) {
			k, _, _ := strings.Cut(e, "=")
			return fmt.Errorf("переменная %s для VM: настоящий секрет — в VM она попадает как есть", k)
		}
	}
	return nil
}
