package policy

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// upstream is the real server: httptest's certificate is for example.com.
type upstream struct {
	*httptest.Server
	mu   sync.Mutex
	seen []string // "METHOD path Authorization"
}

func newUpstream(t *testing.T) *upstream {
	u := &upstream{}
	u.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.seen = append(u.seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		u.mu.Unlock()
		io.WriteString(w, "upstream "+r.URL.Path)
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *upstream) requests() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.seen...)
}

func (u *upstream) roots() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(u.Certificate())
	return p
}

type testProxy struct {
	*Proxy
	addr string
	log  *bytes.Buffer
	ca   *CA
}

func startProxy(t *testing.T, u *upstream, hosts map[string]Host) *testProxy {
	t.Helper()
	ca, err := LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var log syncBuffer
	p := New(Options{Hosts: hosts, CA: ca, Password: "pw", Log: &log, Session: "box-test", Roots: u.roots()})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go p.Serve(ln)
	t.Cleanup(func() { p.Close() })
	return &testProxy{Proxy: p, addr: ln.Addr().String(), log: &log.Buffer, ca: ca}
}

type syncBuffer struct {
	sync.Mutex
	bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}

// client acts like msb: CONNECT to the IP, TLS with the host name in SNI,
// trusting roots for the server certificate.
func (tp *testProxy) client(password string, roots *x509.CertPool) *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(&url.URL{Scheme: "http", User: url.UserPassword(User, password), Host: tp.addr}),
		TLSClientConfig: &tls.Config{ServerName: "example.com", RootCAs: roots},
	}}
}

func do(t *testing.T, c *http.Client, u *upstream, method, path string, header http.Header, body string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, u.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "example.com"
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp, string(data)
}

func TestProxyChecksEveryRequest(t *testing.T) {
	u := newUpstream(t)
	tp := startProxy(t, u, map[string]Host{"example.com": {
		Service: "gitlab",
		Deny:    mustRules(t, "POST,PUT,PATCH,DELETE /api/v4/personal_access_tokens*", "DELETE *"),
	}})
	c := tp.client("pw", tp.ca.Pool()) // msb trusts our CA for this host
	auth := http.Header{"Authorization": {"Bearer real-token"}}

	resp, body := do(t, c, u, "GET", "/api/v4/projects", auth, "")
	if resp.StatusCode != 200 || body != "upstream /api/v4/projects" {
		t.Fatalf("разрешённый запрос: %d %q", resp.StatusCode, body)
	}
	// Same keep-alive connection, next request: checked on its own.
	resp, body = do(t, c, u, "POST", "/api/v4/personal_access_tokens/self/rotate", auth, "")
	if resp.StatusCode != 403 || resp.Header.Get("X-Box-Policy") != "denied" || !strings.Contains(body, "services.gitlab.deny") {
		t.Errorf("перевыпуск токена: %d %q", resp.StatusCode, body)
	}
	for _, h := range []http.Header{
		{"X-Http-Method-Override": {"DELETE"}},
		{"Content-Type": {"application/x-www-form-urlencoded"}},
	} {
		resp, _ = do(t, c, u, "POST", "/api/v4/projects/1", h, "_method=delete&x=1")
		if resp.StatusCode != 403 {
			t.Errorf("POST с подменой метода (%v): %d", h, resp.StatusCode)
		}
	}
	resp, _ = do(t, c, u, "POST", "/api/v4/projects/1/notes", http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}, "body=hi")
	if resp.StatusCode != 200 {
		t.Errorf("обычная форма: %d", resp.StatusCode)
	}
	if got := u.requests(); len(got) != 2 || got[0] != "GET /api/v4/projects Bearer real-token" || !strings.HasPrefix(got[1], "POST /api/v4/projects/1/notes") {
		t.Errorf("до сервера дошло: %q", got)
	}
	if tp.Denied() != 3 {
		t.Errorf("Denied() = %d, ожидали 3", tp.Denied())
	}
	log := tp.log.String()
	if !strings.Contains(log, "box-test example.com POST /api/v4/personal_access_tokens/self/rotate запрещено: services.gitlab.deny") {
		t.Errorf("нет строки в логе: %q", log)
	}
	if strings.Contains(log, "real-token") {
		t.Error("в лог попал токен")
	}
}

// A read-only host (box ask "вопрос") passes GET and HEAD and nothing else, and
// keeps its own rules on top.
func TestProxyReadOnly(t *testing.T) {
	u := newUpstream(t)
	tp := startProxy(t, u, map[string]Host{"example.com": {Service: "jira", ReadOnly: true, Deny: mustRules(t, "GET /secret*")}})
	c := tp.client("pw", tp.ca.Pool())
	for _, m := range []string{"GET", "HEAD"} {
		if resp, _ := do(t, c, u, m, "/rest/api/2/issue/X-1", nil, ""); resp.StatusCode != 200 {
			t.Errorf("%s: %d", m, resp.StatusCode)
		}
	}
	for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		resp, body := do(t, c, u, m, "/rest/api/2/issue/X-1", nil, "")
		if resp.StatusCode != 403 || !strings.Contains(body, "только чтение") {
			t.Errorf("%s: %d %q", m, resp.StatusCode, body)
		}
	}
	if resp, _ := do(t, c, u, "GET", "/secret/x", nil, ""); resp.StatusCode != 403 {
		t.Errorf("deny сервиса поверх чтения: %d", resp.StatusCode)
	}
	// git fetch reads by POST; a push and a fetch turned into DELETE do not pass.
	gitCT := http.Header{"Content-Type": {"application/x-git-upload-pack-request"}}
	for path, want := range map[string]int{
		"/group/repo.git/git-upload-pack":      200,
		"/group/repo/git-upload-pack":          200,
		"/group/repo.git/git-receive-pack":     403,
		"/group/repo.git/git-upload-pack/x":    403,
		"/group/repo.git/git-upload-pack/../x": 403,
		"/group/repo.git/GIT-UPLOAD-PACK":      403,
	} {
		if resp, _ := do(t, c, u, "POST", path, gitCT, ""); resp.StatusCode != want {
			t.Errorf("POST %s: %d, ждали %d", path, resp.StatusCode, want)
		}
	}
	// The suffix alone is not a fetch: GitLab's create-file API, or no git Content-Type.
	if resp, _ := do(t, c, u, "POST", "/api/v4/projects/1/repository/files/git-upload-pack", gitCT, ""); resp.StatusCode != 403 {
		t.Errorf("API под видом git-upload-pack: %d", resp.StatusCode)
	}
	if resp, _ := do(t, c, u, "POST", "/group/repo.git/git-upload-pack", http.Header{"Content-Type": {"application/json"}}, "{}"); resp.StatusCode != 403 {
		t.Errorf("git-upload-pack без Content-Type git: %d", resp.StatusCode)
	}
	// Encoded dot segments reach the rules decoded and are refused, GET included.
	for _, path := range []string{"/rest/api/2/x/..%2Fissue", "/rest/api/2/%2e%2e/issue", "/rest/api/2/issue;x"} {
		if resp, body := do(t, c, u, "GET", path, nil, ""); resp.StatusCode != 403 || !strings.Contains(body, "прокси правил не знает") {
			t.Errorf("GET %s: %d %q", path, resp.StatusCode, body)
		}
	}
	h := http.Header{"X-Http-Method-Override": {"DELETE"}, "Content-Type": gitCT["Content-Type"]}
	if resp, _ := do(t, c, u, "POST", "/group/repo.git/git-upload-pack", h, ""); resp.StatusCode != 403 {
		t.Errorf("git-upload-pack с подменой на DELETE: %d", resp.StatusCode)
	}
}

// Rack reads a form more leniently than Go: no Content-Type, a Content-Type
// mime rejects, ";" between pairs. What the proxy cannot read to the end it refuses.
func TestMethodOverrideFailsClosed(t *testing.T) {
	post := func(ct, query, body string, h http.Header) *http.Request {
		r, _ := http.NewRequest("POST", "https://h/api/v4/projects/1?"+query, strings.NewReader(body))
		if ct != "" {
			r.Header.Set("Content-Type", ct)
		}
		for k, v := range h {
			r.Header[k] = v
		}
		return r
	}
	multi := func(parts ...string) string {
		return "--b\r\n" + strings.Join(parts, "\r\n--b\r\n") + "\r\n--b--\r\n"
	}
	for name, c := range map[string]struct {
		r    *http.Request
		want string // the override expected among the methods; "" for none
		err  bool
	}{
		"без Content-Type": {r: post("", "", "_method=DELETE", nil), want: "DELETE"},
		"форма":            {r: post("application/x-www-form-urlencoded", "", "a=1&_method=delete", nil), want: "DELETE"},
		"повтор параметра в типе":     {r: post("application/x-www-form-urlencoded; a=1; a=2", "", "_method=DELETE", nil), want: "DELETE"},
		"тип заглавными":              {r: post("APPLICATION/X-WWW-FORM-URLENCODED;charset", "", "_method=DELETE", nil), want: "DELETE"},
		"точка с запятой":             {r: post("application/x-www-form-urlencoded", "", "a=1;_method=DELETE", nil), want: "DELETE"},
		"пробел перед именем":         {r: post("application/x-www-form-urlencoded", "", "x=1& _method=DELETE", nil), want: "DELETE"},
		"пробел перед именем в query": {r: post("", "x=1&%20_method=PUT", "", nil)},
		"имя закодировано":            {r: post("application/x-www-form-urlencoded", "", "%5Fmethod=DELETE", nil), want: "DELETE"},
		"плохая escape рядом":         {r: post("application/x-www-form-urlencoded", "", "a=%zz&_method=DELETE", nil), want: "DELETE"},
		"в query":                     {r: post("", "_method=PUT", "", nil), want: "PUT"},
		"заголовок":                   {r: post("", "", "", http.Header{"X-Http-Method-Override": {"patch"}}), want: "PATCH"},
		"X-HTTP-Method":               {r: post("", "", "", http.Header{"X-Http-Method": {"DELETE"}}), want: "DELETE"},
		"JSON не форма":               {r: post("application/json", "", `{"_method":"DELETE"}`, nil)},
		"multipart":                   {r: post("multipart/form-data; boundary=b", "", multi("Content-Disposition: form-data; name=\"x\"\r\n\r\n1", "Content-Disposition: form-data; name=\"_method\"\r\n\r\nDELETE"), nil), want: "DELETE"},
		"multipart без _method":       {r: post("multipart/form-data; boundary=b", "", multi("Content-Disposition: form-data; name=\"x\"\r\n\r\n1"), nil)},
		"multipart с битой частью":    {r: post("multipart/form-data; boundary=b", "", multi("Content-Disposition: form-data; name=\"x\"\r\nbad header line\r\n\r\n1", "Content-Disposition: form-data; name=\"_method\"\r\n\r\nDELETE"), nil), err: true},
		"multipart с двумя name":      {r: post("multipart/form-data; boundary=b", "", multi("Content-Disposition: form-data; name=\"x\"; name=\"_method\"\r\n\r\nDELETE"), nil), err: true},
		"multipart без boundary":      {r: post("multipart/form-data", "", "_method=DELETE", nil), err: true},
		"multipart с повтором в типе": {r: post("multipart/form-data; boundary=b; boundary=c", "", multi("Content-Disposition: form-data; name=\"_method\"\r\n\r\nDELETE"), nil), err: true},
		"обрезанный multipart":        {r: post("multipart/form-data; boundary=b", "", "--b\r\nContent-Disposition: form-data; name=\"x\"\r\n\r\n1", nil), err: true},
	} {
		got, err := methodOverride(c.r)
		switch {
		case c.err && err == nil:
			t.Errorf("%s: ожидался отказ, получено %v", name, got)
		case !c.err && err != nil:
			t.Errorf("%s: %v", name, err)
		case c.want != "" && !slices.Contains(got, c.want):
			t.Errorf("%s: %v, ожидали %s", name, got, c.want)
		case c.want == "" && len(got) > 0:
			t.Errorf("%s: %v, ожидали без подмены", name, got)
		}
	}
	// The body is still there for the server.
	r := post("", "", "_method=DELETE&x=1", nil)
	methodOverride(r)
	if b, _ := io.ReadAll(r.Body); string(b) != "_method=DELETE&x=1" {
		t.Errorf("тело после проверки: %q", b)
	}

	// Rules for any method: what POST turns into does not matter, an odd form passes.
	u := newUpstream(t)
	tp := startProxy(t, u, map[string]Host{"example.com": {Service: "s", Deny: mustRules(t, "* /secret*")}})
	resp, _ := do(t, tp.client("pw", tp.ca.Pool()), u, "POST", "/x", http.Header{"Content-Type": {"multipart/form-data"}}, "junk")
	if resp.StatusCode != 200 {
		t.Errorf("правила без методов, нечитаемая форма: %d", resp.StatusCode)
	}
}

// A missing upstream_ca would fail the server as an unknown authority; the
// agent should read which file is missing instead.
func TestMissingUpstreamCAIsNamed(t *testing.T) {
	u := newUpstream(t)
	missing := filepath.Join(t.TempDir(), "corp-ca.pem")
	tp := startProxy(t, u, map[string]Host{"example.com": {Service: "gitlab", Deny: mustRules(t, "DELETE *"), UpstreamCA: missing}})
	resp, body := do(t, tp.client("pw", tp.ca.Pool()), u, "GET", "/x", nil, "")
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(body, missing) {
		t.Errorf("нет CA: %d %q", resp.StatusCode, body)
	}
	if len(u.requests()) != 0 {
		t.Error("без CA запрос дошёл до сервера")
	}
}

// A request whose Host differs from the SNI would be checked against the
// wrong host's rules.
func TestProxyRefusesHostOtherThanSNI(t *testing.T) {
	u := newUpstream(t)
	tp := startProxy(t, u, map[string]Host{"example.com": {Service: "x", Deny: mustRules(t, "DELETE *")}})
	req, _ := http.NewRequest("GET", u.URL+"/", nil)
	req.Host = "other.example.org"
	resp, err := tp.client("pw", tp.ca.Pool()).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 || len(u.requests()) != 0 {
		t.Errorf("Host ≠ SNI: %d, до сервера дошло %v", resp.StatusCode, u.requests())
	}
}

// Without rules for the host the proxy does not look inside: msb sees the real
// server's certificate, not ours.
func TestProxyTunnelsHostsWithoutRules(t *testing.T) {
	u := newUpstream(t)
	tp := startProxy(t, u, map[string]Host{"gitlab.example.com": {Service: "gitlab", Deny: mustRules(t, "* *")}})
	resp, body := do(t, tp.client("pw", u.roots()), u, "DELETE", "/anything", nil, "")
	if resp.StatusCode != 200 || body != "upstream /anything" {
		t.Errorf("туннель: %d %q", resp.StatusCode, body)
	}
	if resp.TLS == nil || !resp.TLS.PeerCertificates[0].Equal(u.Certificate()) {
		t.Error("в туннеле должен быть сертификат самого сервера")
	}
	if tp.Denied() != 0 {
		t.Error("туннель не проверяется правилами")
	}
}

func TestProxyNeedsPassword(t *testing.T) {
	u := newUpstream(t)
	tp := startProxy(t, u, nil)
	for _, pw := range []string{"", "wrong"} {
		req, _ := http.NewRequest("GET", u.URL+"/", nil)
		_, err := tp.client(pw, u.roots()).Do(req)
		if err == nil || !strings.Contains(err.Error(), "Proxy Authentication Required") {
			t.Errorf("пароль %q: %v", pw, err)
		}
	}
	if len(u.requests()) != 0 {
		t.Error("без пароля запрос дошёл до сервера")
	}
}

// connect opens a CONNECT tunnel through the proxy, as msb does.
func (tp *testProxy) connect(t *testing.T, target string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", tp.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	auth := base64.StdEncoding.EncodeToString([]byte(User + ":pw"))
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", target, target, auth)
	const ok = "HTTP/1.1 200 Connection Established\r\n\r\n"
	got := make([]byte, len(ok))
	if _, err := io.ReadFull(c, got); err != nil || string(got) != ok {
		t.Fatalf("CONNECT: %q, %v", got, err)
	}
	return c
}

// A protocol where the server speaks first (SMTP, SSH) sends no ClientHello:
// the proxy must not hold it for the whole 30 s deadline. And a tunnel must
// not outlive the proxy's Close.
func TestTunnelServerFirstAndClose(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				io.WriteString(c, "220 smtp ready\r\n")
				io.Copy(io.Discard, c)
				c.Close()
			}()
		}
	}()
	tp := startProxy(t, newUpstream(t), nil)
	c := tp.connect(t, ln.Addr().String())
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	start := time.Now()
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || line != "220 smtp ready\r\n" {
		t.Fatalf("приветствие сервера: %q, %v", line, err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("приветствие через %s: прокси ждал ClientHello", d)
	}

	tp.Close()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("туннель жив после Close: %v", err)
	}
}

func TestPeekServerNameReplaysBytes(t *testing.T) {
	client, server := net.Pipe()
	go func() {
		_ = tls.Client(client, &tls.Config{ServerName: "gitlab.example.com", InsecureSkipVerify: true}).Handshake()
	}()
	br := newReader(server)
	name, prefix, err := peekServerName(br)
	if err != nil || name != "gitlab.example.com" || len(prefix) == 0 || prefix[0] != 0x16 {
		t.Errorf("SNI: %q, %d байт, %v", name, len(prefix), err)
	}
	client.Close()
	server.Close()

	name, prefix, _ = peekServerName(newReader(strings.NewReader("GET / HTTP/1.1\r\n\r\n")))
	if name != "" || !strings.HasPrefix("GET / HTTP/1.1\r\n\r\n", string(prefix)) {
		t.Errorf("не TLS: %q, %q", name, prefix)
	}
}

func newReader(r io.Reader) *bufio.Reader { return bufio.NewReader(r) }

// A big upload to a path no method rule covers goes through: the proxy does not
// buffer its body to look for _method.
func TestBigFormUploadToUnruledPath(t *testing.T) {
	u := newUpstream(t)
	tp := startProxy(t, u, map[string]Host{"example.com": {
		Service: "gitlab",
		Deny:    mustRules(t, "POST,PUT,PATCH,DELETE /api/v4/personal_access_tokens*"),
	}})
	c := tp.client("pw", tp.ca.Pool())
	big := strings.Repeat("x", maxFormBody+1024)
	h := http.Header{"Content-Type": {"multipart/form-data; boundary=b"}}
	resp, body := do(t, c, u, "POST", "/api/v4/projects/1/uploads", h, big)
	if resp.StatusCode != 200 {
		t.Fatalf("большая загрузка: %d %q", resp.StatusCode, body)
	}
	resp, _ = do(t, c, u, "POST", "/api/v4/personal_access_tokens/self/rotate", h, big)
	if resp.StatusCode != 403 {
		t.Errorf("то же по запрещённому пути: %d", resp.StatusCode)
	}
}
