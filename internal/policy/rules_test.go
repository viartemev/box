package policy

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

func mustRules(t *testing.T, lines ...string) []Rule {
	t.Helper()
	r, err := ParseRules(lines)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestParseRule(t *testing.T) {
	for _, ok := range []string{"GET *", "* /api/v4/user/*", "POST,PUT /x", "  DELETE   /a*b  "} {
		if _, err := ParseRule(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for bad, want := range map[string]string{
		"GET":             "МЕТОДЫ ПУТЬ",
		"GET /a /b":       "МЕТОДЫ ПУТЬ",
		"get /a":          "заглавными",
		"POST,,PUT /a":    "заглавными",
		"GET api/v4":      "начинается с /",
		"GET https://x/a": "начинается с /",
	} {
		if _, err := ParseRule(bad); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: ожидалась ошибка с %q, получено %v", bad, want, err)
		}
	}
}

// The built-in GitLab rules: the agent reads its token's info but cannot
// rotate, create or revoke tokens, whatever shape the path takes.
func TestDecideGitLabTokens(t *testing.T) {
	h := Host{Service: "gitlab", Deny: mustRules(t,
		"POST,PUT,PATCH,DELETE /api/v4/personal_access_tokens*",
		"* /api/v4/user/personal_access_tokens*",
		"* /api/v4/users/*/personal_access_tokens*",
	)}
	for _, c := range []struct {
		method, path string
		denied       bool
	}{
		{"GET", "/api/v4/projects/1/merge_requests", false},
		{"POST", "/api/v4/projects/1/merge_requests", false},
		{"GET", "/api/v4/personal_access_tokens/self", false},
		{"POST", "/api/v4/personal_access_tokens/self/rotate", true},
		{"post", "/api/v4/personal_access_tokens/self/rotate", true},
		{"POST", "/api/v4/personal_access_tokens/42/rotate", true},
		{"POST", "/api/v4/personal_access_tokens/self/rotate.json", true},
		{"DELETE", "/api/v4/personal_access_tokens/self", true},
		{"POST", "//api/v4//personal_access_tokens/self/rotate", true},
		{"POST", "/API/V4/Personal_Access_Tokens/self/rotate", true},
		{"POST", "/api/v4/user/personal_access_tokens", true},
		{"GET", "/api/v4/user/personal_access_tokens", true},
		{"POST", "/api/v4/users/17/personal_access_tokens", true},
		{"POST", "/api/v4/users/agent-me/personal_access_tokens", true},
	} {
		reason := h.Decide(c.method, c.path)
		if (reason != "") != c.denied {
			t.Errorf("%s %s: запрещён=%v, ожидали %v (%s)", c.method, c.path, reason != "", c.denied, reason)
		}
		if c.denied && !strings.Contains(reason, "services.gitlab.deny") {
			t.Errorf("%s %s: в причине нет правила: %q", c.method, c.path, reason)
		}
	}
}

func TestDecideAllowList(t *testing.T) {
	h := Host{Service: "npm", Allow: mustRules(t, "GET *", "HEAD *"), Deny: mustRules(t, "GET /-/whoami")}
	for _, c := range []struct {
		method, path string
		denied       bool
	}{
		{"GET", "/left-pad", false},
		{"HEAD", "/left-pad/-/left-pad-1.3.0.tgz", false},
		{"PUT", "/left-pad", true},    // npm publish
		{"DELETE", "/left-pad", true}, // npm unpublish
		{"GET", "/-/whoami", true},    // deny wins over allow
	} {
		if got := h.Decide(c.method, c.path) != ""; got != c.denied {
			t.Errorf("%s %s: запрещён=%v, ожидали %v", c.method, c.path, got, c.denied)
		}
	}
	if (Host{}).Decide("DELETE", "/anything") != "" || !(Host{}).Empty() {
		t.Error("без правил всё разрешено")
	}
}

// Rails and Grape route "/merge/" and "/merge.json" to "/merge": a deny rule
// without a trailing * must still catch them. Allow rules stay strict.
func TestDenyCatchesTrailingSlashAndFormat(t *testing.T) {
	h := Host{Service: "gitlab", Deny: mustRules(t, "PUT /api/v4/projects/*/merge")}
	for _, c := range []struct {
		path   string
		denied bool
	}{
		{"/api/v4/projects/1/merge", true},
		{"/api/v4/projects/1/merge/", true},
		{"/api/v4/projects/1/merge.json", true},
		{"/api/v4/projects/1/merge.JSON", true},
		{"/api/v4/projects/1/merge.xml", true},
		{"/api/v4/projects/1/merge.json/", true},
		{"/api/v4/projects/1/merge/.json", true},
		{"/api/v4/projects/1/merge_requests", false},
		{"/api/v4/projects/1/merged.json", false},
	} {
		if got := h.Decide("PUT", c.path) != ""; got != c.denied {
			t.Errorf("PUT %s: запрещён=%v, ожидали %v", c.path, got, c.denied)
		}
	}
	allow := Host{Service: "npm", Allow: mustRules(t, "GET /left-pad")}
	for _, p := range []string{"/left-pad/", "/left-pad.json"} {
		if allow.Decide("GET", p) == "" {
			t.Errorf("GET %s: allow должен сравнивать путь строго", p)
		}
	}
}

func TestGlob(t *testing.T) {
	for _, c := range []struct {
		pattern, s string
		want       bool
	}{
		{"*", "", true},
		{"/a", "/a", true},
		{"/a", "/a/", false},
		{"/a*", "/a/b/c", true},
		{"/a/*/c", "/a/b/x/c", true},
		{"/a/*/c", "/a/c", false},
		{"*ab*b", "ab", false},
		{"*ab*b", "abb", true},
		{"/x*y*z", "/x1y2z", true},
		{"/x*y*z", "/x1z", false},
	} {
		if got := glob(c.pattern, c.s); got != c.want {
			t.Errorf("glob(%q, %q) = %v", c.pattern, c.s, got)
		}
	}
}

func TestCanonical(t *testing.T) {
	for in, want := range map[string]string{
		"":          "/",
		"/":         "/",
		"//a///b":   "/a/b",
		"/a/./b/":   "/a/b/",
		"/a/../../": "/",
		"a/b":       "/a/b",
	} {
		if got := Canonical(in); got != want {
			t.Errorf("Canonical(%q) = %q, ожидали %q", in, got, want)
		}
	}
}

// A path the server may route differently from its canonical form is refused
// for a host with rules: path parameters after ";" and dot segments, also when
// they came encoded ("..%2F" and "%2e%2e" are already decoded in URL.Path).
func TestDecideRefusesAmbiguousPaths(t *testing.T) {
	h := Host{Service: "gitlab", Deny: mustRules(t, "POST /api/v4/personal_access_tokens*")}
	for _, raw := range []string{
		"/api/v4/x/../personal_access_tokens/self/rotate",
		"/api/v4/x/..%2Fpersonal_access_tokens/self/rotate",
		"/api/v4/x/%2e%2e/personal_access_tokens/self/rotate",
		"/api/v4/./projects",
		"/api/v4/projects/..",
		"/api/v4/projects;x=1/1",
		"/api/v4/projects/1%3Bx",
	} {
		u, err := url.Parse("https://h" + raw)
		if err != nil {
			t.Fatal(err)
		}
		for _, host := range []Host{h, {Service: "jira", ReadOnly: true}} {
			if reason := host.Decide("GET", u.Path); !strings.Contains(reason, "прокси правил не знает") {
				t.Errorf("%s GET %s: причина %q", host.Service, raw, reason)
			}
		}
		if (Host{}).Decide("GET", u.Path) != "" {
			t.Errorf("GET %s: хост без правил не проверяется", raw)
		}
	}
	for _, p := range []string{"/api/v4/projects/a..b", "/api/v4/projects/.hidden", "/group/repo.git/info/refs", "/a/.../b"} {
		if reason := h.Decide("GET", p); reason != "" {
			t.Errorf("GET %s: %s", p, reason)
		}
	}
}

// read_only passes a POST to git-upload-pack only in its smart HTTP shape:
// the same path suffix under /api/ is GitLab's create-file API.
func TestReadOnlyGitFetchShape(t *testing.T) {
	h := Host{Service: "gitlab", ReadOnly: true}
	const git = "application/x-git-upload-pack-request"
	for _, c := range []struct {
		path, ct string
		denied   bool
	}{
		{"/group/repo.git/git-upload-pack", git, false},
		{"/group/sub/repo/git-upload-pack", git, false},
		{"/group/repo.git/git-upload-pack", "Application/X-Git-Upload-Pack-Request; charset=utf-8", false},
		{"/group/repo.git/git-upload-pack", "", true},
		{"/group/repo.git/git-upload-pack", "application/json", true},
		{"/group/repo.git/git-upload-pack", "application/x-git-receive-pack-request", true},
		{"/api/v4/projects/1/repository/files/git-upload-pack", git, true},
		{"/api/v4/projects/1/repository/files/git-upload-pack", "application/json", true},
		{"/API/v4/projects/1/repository/files/git-upload-pack", git, true},
		{"//api/v4/projects/1/repository/files/git-upload-pack", git, true},
		{"/group/repo.git/git-receive-pack", git, true},
	} {
		if got := h.DecideRequest("POST", c.path, c.ct) != ""; got != c.denied {
			t.Errorf("POST %s (%q): запрещён=%v, ожидали %v", c.path, c.ct, got, c.denied)
		}
	}
}

// Rules travel to the background proxy of box task -d as JSON.
func TestHostJSONRoundTrip(t *testing.T) {
	h := Host{Service: "gitlab", Allow: mustRules(t, "GET *"), Deny: mustRules(t, "POST /a*"), UpstreamCA: "/ca.pem"}
	data, err := json.Marshal(map[string]Host{"g.example.com": h})
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]Host
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	got := back["g.example.com"]
	if got.Decide("POST", "/abc") == "" || got.Decide("GET", "/x") != "" || got.UpstreamCA != "/ca.pem" {
		t.Errorf("правила потерялись: %s → %+v", data, got)
	}
	// The background task's proxy gets the hosts as JSON: read-only must survive it.
	data, _ = json.Marshal(Host{Service: "jira", ReadOnly: true})
	var ro Host
	if err := json.Unmarshal(data, &ro); err != nil || ro.Empty() || ro.Decide("POST", "/x") == "" {
		t.Errorf("только чтение потерялось: %s → %+v %v", data, ro, err)
	}
	if err := json.Unmarshal([]byte(`{"h":{"deny":["nope"]}}`), &back); err == nil {
		t.Error("неверное правило в JSON должно быть ошибкой")
	}
}

func TestOverrideMattersOnlyForMethodRulePaths(t *testing.T) {
	h := Host{Service: "gitlab", Deny: mustRules(t, "POST,PUT,PATCH,DELETE /api/v4/personal_access_tokens*")}
	for path, want := range map[string]bool{
		"/api/v4/projects/1/uploads":              false,
		"/api/v4/personal_access_tokens/self":     true,
		"//api/v4/../v4/personal_access_tokens/1": true,
		"/api/v4/PERSONAL_ACCESS_TOKENS":          true,
	} {
		if got := h.overrideMatters(path); got != want {
			t.Errorf("overrideMatters(%q) = %v, want %v", path, got, want)
		}
	}
	if (Host{Service: "x", ReadOnly: true}).overrideMatters("/anything") != true {
		t.Error("a read-only host must always look at the override")
	}
	if (Host{Service: "x", Deny: mustRules(t, "* /admin*")}).overrideMatters("/admin/x") {
		t.Error("a rule for any method does not depend on the override")
	}
}
