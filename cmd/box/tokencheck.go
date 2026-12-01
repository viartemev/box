package main

import (
	"fmt"
	"net/http"
	"os"
	"time"

	"box/internal/config"
	"box/internal/gitlab"
	"box/internal/keychain"
	"box/internal/sandbox"
)

// watchGitLabTokens guards against an agent that issues itself a real token.
// The placeholder works on every GitLab endpoint, including
// POST /personal_access_tokens/self/rotate: the new token comes back in the
// response body, inside the VM, and the one in the Keychain is revoked. msb
// filters by host, not by path, so the call cannot be blocked; what box can do
// is notice that a token that was alive before the session is dead after it.
//
// The check before the session runs in the background: with GitLab out of
// reach it must not delay the start. The returned function reports the result.
//
// Only the services the session reaches are watched (--untrusted has no GitLab
// in the VM), and GitLab gets a few seconds: a short session must not hang on
// exit waiting for an unreachable host.
func watchGitLabTokens(cfg *config.Config, s sandbox.Session) (after func()) {
	names, err := sandbox.SessionServices(cfg, s)
	if err != nil {
		return func() {}
	}
	type watched struct {
		svc    config.Service
		client *http.Client
		before chan bool
	}
	var list []watched
	for _, name := range names {
		svc := cfg.Services[name]
		if svc.Rotate != "gitlab-pat" || svc.Secret == "" {
			continue
		}
		token, err := keychain.Get(svc.Secret)
		if err != nil {
			continue
		}
		client := gitlabClient(cfg, svc)
		if client == nil {
			client = &http.Client{}
		}
		client.Timeout = 3 * time.Second
		w := watched{svc: svc, client: client, before: make(chan bool, 1)}
		go func() {
			alive, err := gitlab.TokenAlive(w.client, svc.Host, token)
			w.before <- alive && err == nil
		}()
		list = append(list, w)
	}
	return func() {
		for _, w := range list {
			if !<-w.before {
				continue // dead or unknown before the session: nothing to compare with
			}
			token, err := keychain.Get(w.svc.Secret)
			if err != nil {
				continue
			}
			if alive, err := gitlab.TokenAlive(w.client, w.svc.Host, token); err == nil && !alive {
				fmt.Fprintf(os.Stderr, `
box: ВНИМАНИЕ: токен %[1]s был действителен до сессии, а теперь GitLab его не принимает.
  Так бывает, если агент перевыпустил токен через API и получил настоящий себе.
  Зайдите в GitLab под учёткой агента, отзовите ВСЕ её токены, создайте новый PAT
  и сохраните его: box login %[1]s
`, w.svc.Secret)
			}
		}
	}
}
