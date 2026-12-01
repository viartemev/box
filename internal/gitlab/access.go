package gitlab

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

// MergeRights lists projects where the token's account is Maintainer or
// Owner, and whether it is an administrator. Projects under own (the account's
// namespace and the fork namespace of task mode) are left out: the agent owns
// its forks by design. box promises that merging stays
// with a human; that holds only while the agent's account cannot merge into
// protected branches itself, and nothing in box enforces it.
func MergeRights(client *http.Client, host, token string, own ...string) (projects []string, admin bool, err error) {
	get := func(path string, out any) error {
		req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("https://%s/api/v4/%s", host, path), nil)
		if err != nil {
			return err
		}
		req.Header.Set("PRIVATE-TOKEN", token)
		resp, err := do(client, req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("GitLab: %s", resp.Status)
		}
		return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
	}
	var user struct {
		Username string `json:"username"`
		IsAdmin  bool   `json:"is_admin"`
	}
	if err := get("user", &user); err != nil {
		return nil, false, err
	}
	var list []struct {
		Path string `json:"path_with_namespace"`
	}
	// 40 is Maintainer: by default the lowest role allowed to merge into a protected branch.
	if err := get("projects?membership=true&min_access_level=40&simple=true&per_page=20", &list); err != nil {
		return nil, false, err
	}
	own = append(own, user.Username)
	for _, p := range list {
		if !slices.ContainsFunc(own, func(ns string) bool { return ns != "" && strings.HasPrefix(p.Path, ns+"/") }) {
			projects = append(projects, p.Path)
		}
	}
	return projects, user.IsAdmin, nil
}
