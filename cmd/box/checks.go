package main

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"box/internal/auth"
	"box/internal/config"
	"box/internal/dns"
	"box/internal/gitlab"
	"box/internal/keychain"
	"box/internal/sandbox"
)

// Host-side checks shared by box doctor and the start of a session: the msb
// version, corporate CA files and how long the tokens in running VMs last.

// expiringSoon: a token with less than this left breaks a running VM before
// the next working day, and a VM gets new tokens only when it restarts.
const expiringSoon = 24 * time.Hour

// warnEnvironment warns about what will break in a session without stopping
// it: an msb that box was not checked with, a missing corporate CA.
func warnEnvironment(cfg *config.Config, names []string) {
	if v, err := sandbox.InstalledMsbVersion(); err == nil {
		if err := sandbox.CheckMsbVersion(v); err != nil {
			fmt.Fprintf(os.Stderr, "box: предупреждение: microsandbox %s, а box проверен с %s (подробнее: box doctor)\n", v, sandbox.MsbVersion)
		}
	}
	if len(names) > 0 && cfg.DNS.Listen != "" {
		if err := dns.CheckPublic(cfg); err != nil {
			fmt.Fprintf(os.Stderr, "box: предупреждение: %v (подробнее: box doctor --net)\n", err)
		}
	}
	for _, ca := range upstreamCAs(cfg, names) {
		if err := checkCAFile(ca.path); err != nil {
			fmt.Fprintf(os.Stderr, "box: предупреждение: корпоративный CA: %v — TLS к %s из VM не пройдёт (подробнее: box doctor)\n", err, strings.Join(ca.hosts, ", "))
		}
	}
}

type caUse struct {
	path  string
	hosts []string
}

// upstreamCAs lists each upstream_ca of the given services once, with the
// hosts that need it, in a stable order.
func upstreamCAs(cfg *config.Config, names []string) []caUse {
	names = append([]string(nil), names...)
	sort.Strings(names)
	var out []caUse
	idx := map[string]int{}
	for _, n := range names {
		svc := cfg.Services[n]
		if svc.UpstreamCA == "" {
			continue
		}
		i, ok := idx[svc.UpstreamCA]
		if !ok {
			i = len(out)
			idx[svc.UpstreamCA] = i
			out = append(out, caUse{path: svc.UpstreamCA})
		}
		out[i].hosts = append(out[i].hosts, svc.Host)
	}
	return out
}

// checkCAFile checks that a CA file holds at least one certificate. The
// sandbox skips a missing file without a word, and TLS to the corporate host
// then fails inside the VM with an unclear error.
func checkCAFile(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("нет файла %s", path)
	}
	if err != nil {
		return err
	}
	for {
		var b *pem.Block
		b, data = pem.Decode(data)
		if b == nil {
			return fmt.Errorf("в %s нет ни одного сертификата PEM", path)
		}
		if b.Type != "CERTIFICATE" {
			continue
		}
		if _, err := x509.ParseCertificate(b.Bytes); err == nil {
			return nil
		}
	}
}

// caCheck is checkCAFile with the way out for box doctor.
func caCheck(ca caUse) error {
	if err := checkCAFile(ca.path); err != nil {
		return fmt.Errorf("%v: TLS к %s из VM не пройдёт. Запустите box setup: он возьмёт CA домена компании из Keychain "+
			"или из цепочки корпоративного хоста, которой доверяет этот компьютер; свой файл — CORP_CA_FILE=/путь/к/ca.pem box setup",
			err, strings.Join(ca.hosts, ", "))
	}
	return nil
}

// expires says when a token expires, relative to now and as a local time.
func expires(at, now time.Time) string {
	stamp := at.Local().Format("2006-01-02 15:04")
	switch d := at.Sub(now); {
	case d <= 0:
		return "истёк " + stamp
	case d < time.Hour:
		return fmt.Sprintf("истекает через %d мин (%s)", int(d.Minutes()), stamp)
	case d < 48*time.Hour:
		return fmt.Sprintf("истекает через %d ч (%s)", int(d.Hours()), stamp)
	default:
		return fmt.Sprintf("истекает через %d д (%s)", int(d.Hours()/24), stamp)
	}
}

// patWarning is the warning for an agent's GitLab token that runs out within a
// day while running VMs hold it: rotation waits for them, and they get a new
// token only when restarted. Empty when there is nothing to say.
func patWarning(secret string, at, now time.Time) string {
	if at.IsZero() || at.Sub(now) >= expiringSoon {
		return ""
	}
	return fmt.Sprintf("box: предупреждение: токен %s %s, а работающие машины box держат его.\n"+
		"  Перевыпустите токен (box rotate) и перезапустите машины, иначе GitLab в них перестанет отвечать", secret, expires(at, now))
}

// expiringPATs returns patWarning for every agent's GitLab token: for
// box machine up of a running machine, where box neither rotates nor asked GitLab.
// GitLab gets a few seconds: the plugin is waiting.
func expiringPATs(cfg *config.Config, store auth.Store, now time.Time) []string {
	var out []string
	for _, n := range slices.Sorted(maps.Keys(cfg.Services)) {
		svc := cfg.Services[n]
		if svc.Rotate != "gitlab-pat" || svc.Secret == "" {
			continue
		}
		token, err := store.Get(svc.Secret)
		if err != nil {
			continue
		}
		client := gitlabClient(cfg, svc)
		if client == nil {
			client = &http.Client{}
		}
		client.Timeout = 3 * time.Second
		at, err := gitlab.Expiry(client, svc.Host, token)
		if err != nil {
			continue // unknown: rotation and the check after a session speak for it
		}
		if w := patWarning(svc.Secret, at, now); w != "" {
			out = append(out, w)
		}
	}
	return out
}

// patCheck reports the agent's GitLab token for box doctor. A token about to
// expire is a failure only while VMs hold it: otherwise the next start of box
// rotates it.
func patCheck(client *http.Client, svc config.Service, token string, busy bool, now time.Time) (string, error) {
	name := "срок токена " + svc.Secret
	at, err := gitlab.Expiry(client, svc.Host, token)
	if err != nil {
		return name, fmt.Errorf("не удалось узнать (%v). Если GitLab не принимает токен — нужен новый PAT учётки агента: box login %s", err, svc.Secret)
	}
	name += ": " + expires(at, now)
	if busy && at.Sub(now) < expiringSoon {
		return name, errors.New("его держат работающие машины box: box rotate и перезапуск машин")
	}
	return name, nil
}

// loginCheck reports how long the token of a subscription login (auth driver)
// lasts. box refreshes it when a session starts; a running VM keeps the one it
// started with, which expires no later than the stored one. ok is false when
// there is nothing to report: no such scheme, no expiry or no login.
func loginCheck(svc config.Service, store auth.Store, busy bool, now time.Time) (name string, ok bool, err error) {
	d, err := auth.Get(svc.Auth)
	if err != nil || d.Expiry == nil {
		return "", false, nil
	}
	name = "срок access-токена " + svc.Secret
	at, err := d.Expiry(store, svc.Secret)
	if errors.Is(err, keychain.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return name, true, err
	}
	name += ": " + expires(at, now)
	if busy && at.Sub(now) < expiringSoon {
		return name, true, errors.New("его держат работающие машины box: перезапустите их, при старте box обновит токен")
	}
	return name, true, nil
}
