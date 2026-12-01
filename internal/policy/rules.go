// Package policy filters HTTPS requests of a sandbox by method and path.
//
// msb checks only the host and port. With --proxy it sends every outbound
// connection, already past its own TLS interception and secret substitution,
// as CONNECT to a proxy on the host. Proxy terminates TLS again for the hosts
// that have rules (msb trusts its CA for them through
// --tls-upstream-ca-cert-for), checks each request and forwards it to the real
// server. Other hosts pass through as a plain tunnel. See docs/policy-proxy.md.
package policy

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Rule is one "METHODS PATTERN" line of services.<name>.allow or .deny:
// "GET *", "POST,PUT /api/v4/user/*". METHODS is "*" or a comma-separated
// list; in PATTERN "*" matches any run of characters, "/" included.
type Rule struct {
	text    string
	methods []string // nil: any method
	pattern string
}

var methodName = regexp.MustCompile(`^[A-Z]+$`)

// ParseRule reads one rule. Errors are phrased for the config check.
func ParseRule(s string) (Rule, error) {
	f := strings.Fields(s)
	if len(f) != 2 {
		return Rule{}, fmt.Errorf("правило %q: нужно «МЕТОДЫ ПУТЬ», например «GET *» или «POST,PUT /api/v4/user/*»", s)
	}
	r := Rule{text: f[0] + " " + f[1], pattern: f[1]}
	if f[0] != "*" {
		for _, m := range strings.Split(f[0], ",") {
			if !methodName.MatchString(m) {
				return Rule{}, fmt.Errorf("правило %q: метод %q — заглавными буквами, например GET, или *", s, m)
			}
			r.methods = append(r.methods, m)
		}
	}
	if r.pattern != "*" && !strings.HasPrefix(r.pattern, "/") {
		return Rule{}, fmt.Errorf("правило %q: путь начинается с / (или *)", s)
	}
	return r, nil
}

func (r Rule) String() string { return r.text }

func (r Rule) MarshalText() ([]byte, error) { return []byte(r.text), nil }

func (r *Rule) UnmarshalText(b []byte) error {
	p, err := ParseRule(string(b))
	if err != nil {
		return err
	}
	*r = p
	return nil
}

func (r Rule) matches(method, canonical string) bool {
	if r.methods != nil && !containsFold(r.methods, method) {
		return false
	}
	return glob(strings.ToLower(r.pattern), strings.ToLower(canonical))
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}

// glob matches s against a pattern where "*" is any run of characters.
func glob(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, p := range parts[1 : len(parts)-1] {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return strings.HasSuffix(s, last)
}

// Host holds the rules of one host. A request passes when it matches an allow
// rule (or there are none) and no deny rule: deny wins. ReadOnly lets only
// GET, HEAD and a git fetch through, before the rules.
type Host struct {
	// Service names the config entry, for messages: services.<Service>.deny.
	Service  string `json:"service"`
	Allow    []Rule `json:"allow,omitempty"`
	Deny     []Rule `json:"deny,omitempty"`
	ReadOnly bool   `json:"read_only,omitempty"`
	// UpstreamCA is an extra CA file for the real server (a corporate GitLab).
	UpstreamCA string `json:"upstream_ca,omitempty"`
}

// Empty reports whether the host has no rules: its traffic is not inspected.
func (h Host) Empty() bool { return len(h.Allow) == 0 && len(h.Deny) == 0 && !h.ReadOnly }

// overrideMatters reports whether what a POST to urlPath turns into on the
// server can change the decision: only a rule that names methods and matches
// the path can tell DELETE from POST there. For any other path the proxy does
// not need to read the body at all. A read-only host always asks: a POST that
// passed it (a git fetch) must not turn into a write.
func (h Host) overrideMatters(urlPath string) bool {
	if h.ReadOnly {
		return true
	}
	forms := denyForms(Canonical(urlPath))
	for _, r := range append(slices.Clone(h.Allow), h.Deny...) {
		if r.methods == nil {
			continue
		}
		for _, f := range forms {
			if glob(strings.ToLower(r.pattern), strings.ToLower(f)) {
				return true
			}
		}
	}
	return false
}

// Decide returns why the request is refused, or "" when it may pass. path is
// the request path as the server will decode it (URL.Path); it is compared in
// its canonical form, so "//x", "/a/../x" and case games do not slip past a deny.
func (h Host) Decide(method, urlPath string) string {
	return h.DecideRequest(method, urlPath, "")
}

// DecideRequest is Decide that also sees the request's Content-Type header:
// it tells a git fetch from an API call at a path that ends the same.
func (h Host) DecideRequest(method, urlPath, contentType string) string {
	if !h.Empty() {
		if reason := unsafePath(urlPath); reason != "" {
			return reason
		}
	}
	p := Canonical(urlPath)
	if h.ReadOnly && !strings.EqualFold(method, "GET") && !strings.EqualFold(method, "HEAD") && !gitFetch(method, p, contentType) {
		return fmt.Sprintf("%s: только чтение (GET, HEAD и git fetch) в этой сессии", h.Service)
	}
	forms := denyForms(p)
	for _, r := range h.Deny {
		for _, f := range forms {
			if r.matches(method, f) {
				return fmt.Sprintf("services.%s.deny «%s»", h.Service, r)
			}
		}
	}
	if len(h.Allow) == 0 {
		return ""
	}
	for _, r := range h.Allow {
		if r.matches(method, p) {
			return ""
		}
	}
	return fmt.Sprintf("services.%s.allow: ни одно правило не подходит", h.Service)
}

// gitFetch reports a git fetch over HTTPS: clone, fetch, ls-remote and Go
// modules from a git host send the wanted refs by POST to git-upload-pack,
// which only reads. A push goes to git-receive-pack and stays refused. The
// path suffix alone is not enough: "/api/v4/projects/1/repository/files/git-upload-pack"
// is GitLab's create-file API, so the request must look like smart HTTP too.
func gitFetch(method, p, contentType string) bool {
	ct, _, _ := strings.Cut(contentType, ";")
	return method == "POST" && strings.HasSuffix(p, "/git-upload-pack") &&
		!strings.HasPrefix(strings.ToLower(p), "/api/") &&
		strings.EqualFold(strings.TrimSpace(ct), "application/x-git-upload-pack-request")
}

// unsafePath refuses a decoded path the server may route differently from its
// canonical form: a "." or ".." segment (a server that got "..%2F" may keep it
// as part of one segment, where Canonical folds it), and ";", after which
// Tomcat and others cut path parameters off before routing.
func unsafePath(urlPath string) string {
	if strings.Contains(urlPath, ";") {
		return "путь с «;»: прокси правил не знает, как сервер его разберёт"
	}
	for _, seg := range strings.Split(urlPath, "/") {
		if seg == "." || seg == ".." {
			return "путь с сегментом «.» или «..»: прокси правил не знает, как сервер его разберёт"
		}
	}
	return ""
}

// Canonical cleans a decoded path: "/a//b/../c" becomes "/a/c".
func Canonical(p string) string {
	c := path.Clean("/" + p)
	// Clean drops a trailing slash, but "/x/" and "/x" may be different routes.
	if strings.HasSuffix(p, "/") && c != "/" {
		c += "/"
	}
	return c
}

// denyForms are the paths a deny rule is checked against: the canonical one,
// and the route it reaches on the server. Rails and Grape (GitLab) route
// "/merge/" and "/merge.json" to "/merge", so "PUT /api/v4/projects/*/merge"
// must catch them too. Allow rules stay strict: there a looser match would let
// more through, not less.
func denyForms(p string) []string {
	forms := []string{p}
	for {
		q := p
		if len(q) > 1 {
			q = strings.TrimSuffix(q, "/")
		}
		lower := strings.ToLower(q)
		for _, ext := range []string{".json", ".xml"} {
			if strings.HasSuffix(lower, ext) && len(q) > len(ext)+1 {
				q = q[:len(q)-len(ext)]
				break
			}
		}
		if q == p {
			return forms
		}
		forms = append(forms, q)
		p = q
	}
}

// ParseRules reads a list of rules, joining all errors.
func ParseRules(lines []string) ([]Rule, error) {
	var out []Rule
	var errs []error
	for _, l := range lines {
		r, err := ParseRule(l)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		out = append(out, r)
	}
	return out, errors.Join(errs...)
}
