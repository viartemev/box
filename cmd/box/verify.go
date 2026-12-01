package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"time"

	"box/internal/config"
	"box/internal/gitlab"
)

// errTokenRefused: the service answered and does not take the token.
var errTokenRefused = errors.New("токен не подошёл")

// verifyToken tries the token on the service's verify path. It returns who the
// token belongs to, if the answer says so. errTokenRefused means a wrong token;
// any other error means the service could not tell (unreachable, a redirect to
// SSO) and the token may be fine.
func verifyToken(client *http.Client, svc config.Service, token string) (string, error) {
	// Never follow a redirect with the token: an SSO portal would get it.
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client = &c
	host := svc.Host
	if svc.TCPPort() != 443 {
		host += ":" + strconv.Itoa(svc.TCPPort())
	}
	req, err := http.NewRequest(http.MethodGet, "https://"+host+svc.Verify, nil)
	if err != nil {
		return "", err
	}
	header, scheme := svc.AuthHeader()
	if header == "" {
		header = "Authorization"
	}
	value := token
	switch {
	case svc.User != "":
		value = "Basic " + base64.StdEncoding.EncodeToString([]byte(svc.User+":"+token))
	case scheme != "":
		value = scheme + " " + token
	}
	req.Header.Set(header, value)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return "", fmt.Errorf("%w: %s ответил %s", errTokenRefused, svc.Host, resp.Status)
	case resp.StatusCode/100 == 3:
		return "", fmt.Errorf("%s перенаправляет запрос (%s): похоже на вход через SSO", svc.Host, resp.Status)
	case resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("%s ответил %s", svc.Host, resp.Status)
	}
	// Who the token is: Jira (name), Confluence (username), GitLab and GitHub (username, login).
	var who map[string]any
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&who)
	for _, k := range []string{"username", "login", "name", "displayName"} {
		if v, ok := who[k].(string); ok && v != "" {
			return v, nil
		}
	}
	return "", nil
}

// checkVerifiedLogin tries the token on every service of the secret that has a
// verify path. A refused token is not stored; a service that cannot tell only warns.
func checkVerifiedLogin(cfg *config.Config, name, token string) error {
	for _, svcName := range slices.Sorted(maps.Keys(cfg.Services)) {
		svc := cfg.Services[svcName]
		if svc.Secret != name || svc.Verify == "" {
			continue
		}
		// Internal hosts resolve through box's DNS and trust the corporate CA, as in the VM.
		client := gitlab.NewClient(cfg.DNS.Listen, svc.UpstreamCA)
		if svc.DNS != "corp" {
			client = &http.Client{Timeout: 15 * time.Second}
		}
		user, err := verifyToken(client, svc, token)
		switch {
		case errors.Is(err, errTokenRefused):
			return fmt.Errorf("%w — токен не сохранён", err)
		case err != nil:
			fmt.Fprintf(os.Stderr, "box: предупреждение: токен не проверен: %v. Сохраняю как есть.\n", err)
		case user != "":
			fmt.Fprintf(os.Stderr, "box: токен проверен на %s: %s\n", svc.Host, user)
		default:
			fmt.Fprintf(os.Stderr, "box: токен проверен на %s\n", svc.Host)
		}
	}
	return nil
}
