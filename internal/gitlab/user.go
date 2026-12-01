package gitlab

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// AgentPrefix starts the username of an agent's GitLab account (agent-<login>, ADR-002).
const AgentPrefix = "agent-"

var (
	// ErrNotAgent: the token belongs to a person or an administrator, not to an
	// agent's account. Rotating it would revoke someone's own PAT, and the
	// agent would work with that person's rights.
	ErrNotAgent = errors.New("токен не учётки агента")
	// ErrUnreachable: GitLab did not answer (no VPN, no resolver), so the
	// account is unknown.
	ErrUnreachable = errors.New("GitLab недоступен")
)

// CheckAgent asks GitLab whose token this is and refuses anything but an agent's
// account: the username must be want, or start with AgentPrefix when want is
// empty, and the account must not be an administrator. It returns the username.
func CheckAgent(client *http.Client, host, token, want string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://%s/api/v4/user", host), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("PRIVATE-TOKEN", token)
	resp, err := do(client, req)
	if errors.Is(err, ErrRedirect) {
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitLab /user: %s", resp.Status)
	}
	var user struct {
		Username string `json:"username"`
		IsAdmin  bool   `json:"is_admin"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&user); err != nil || user.Username == "" {
		return "", errors.New("GitLab /user: в ответе нет username")
	}
	switch {
	case user.IsAdmin:
		return user.Username, fmt.Errorf("%w: %s — администратор GitLab", ErrNotAgent, user.Username)
	case want != "" && user.Username != want:
		return user.Username, fmt.Errorf("%w: %s, а в конфиге agent_user: %s", ErrNotAgent, user.Username, want)
	case want == "" && !strings.HasPrefix(user.Username, AgentPrefix):
		return user.Username, fmt.Errorf("%w: %s — имя не начинается с %s", ErrNotAgent, user.Username, AgentPrefix)
	}
	return user.Username, nil
}
