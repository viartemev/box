package gitlab

import (
	"fmt"
	"net/http"
)

// TokenAlive reports whether GitLab still accepts the token. false with a nil
// error means GitLab answered 401: the token is revoked or expired.
func TokenAlive(client *http.Client, host, token string) (bool, error) {
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://%s/api/v4/personal_access_tokens/self", host), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("PRIVATE-TOKEN", token)
	resp, err := do(client, req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusUnauthorized:
		return false, nil
	}
	return false, fmt.Errorf("проверка токена GitLab: %s", resp.Status)
}
