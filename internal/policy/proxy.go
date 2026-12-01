package policy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// User is the proxy login msb sends (--http-connect-username).
const User = "box"

// Options configure a Proxy.
type Options struct {
	// Hosts maps a lower-case host name to its rules. Hosts without rules are
	// tunnelled untouched and need not be listed.
	Hosts map[string]Host
	CA    *CA
	// Password is checked in Proxy-Authorization: the proxy listens on the
	// host's loopback, where any process of the user could otherwise use it.
	Password string
	// Log gets one line per refused request. Headers are never written: they
	// hold real tokens, substituted by msb before the request reaches the proxy.
	Log io.Writer
	// Session names the sandbox in the log.
	Session string
	// Roots are the system roots for upstream servers; nil means the system pool.
	Roots *x509.CertPool
}

// Proxy is an HTTP CONNECT proxy for msb's --proxy.
type Proxy struct {
	opts   Options
	conns  chan net.Conn // TLS connections of hosts with rules, served by srv
	srv    *http.Server
	denied atomic.Int64

	mu         sync.Mutex
	transports map[string]*http.Transport // by host and upstream address
	// live are the connections from msb and the tunnels' upstream ones: Close
	// ends them, so no tunnel outlives the session's proxy.
	live map[net.Conn]struct{}
	// lns are the listeners given to Serve: Close shuts them itself, so the
	// port refuses as soon as Close returns.
	lns       []net.Listener
	logMu     sync.Mutex
	closed    chan struct{}
	closeOnce sync.Once
}

func New(opts Options) *Proxy {
	p := &Proxy{
		opts:       opts,
		conns:      make(chan net.Conn),
		transports: map[string]*http.Transport{},
		live:       map[net.Conn]struct{}{},
		closed:     make(chan struct{}),
	}
	p.srv = &http.Server{
		Handler:           http.HandlerFunc(p.serveHTTP),
		ReadHeaderTimeout: time.Minute,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, c.(*mitmConn))
		},
		ErrorLog: log.New(io.Discard, "", 0),
	}
	go func() { _ = p.srv.Serve(&chanListener{p: p}) }()
	return p
}

// Denied is how many requests the rules refused.
func (p *Proxy) Denied() int { return int(p.denied.Load()) }

// Close stops serving and ends every connection, tunnels included; Serve returns.
func (p *Proxy) Close() error {
	p.closeOnce.Do(func() { close(p.closed) })
	err := p.srv.Close()
	p.mu.Lock()
	for _, t := range p.transports {
		t.CloseIdleConnections()
	}
	for c := range p.live {
		c.Close()
	}
	clear(p.live)
	for _, ln := range p.lns {
		ln.Close()
	}
	p.lns = nil
	p.mu.Unlock()
	return err
}

// track registers a connection for Close; false (and the connection closed)
// once the proxy is closed.
func (p *Proxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	select {
	case <-p.closed:
		c.Close()
		return false
	default:
	}
	p.live[c] = struct{}{}
	return true
}

func (p *Proxy) untrack(c net.Conn) {
	p.mu.Lock()
	delete(p.live, c)
	p.mu.Unlock()
}

// Serve accepts msb's connections until ln is closed or Close is called.
func (p *Proxy) Serve(ln net.Listener) error {
	p.mu.Lock()
	select {
	case <-p.closed:
		p.mu.Unlock()
		ln.Close()
		return nil
	default:
	}
	p.lns = append(p.lns, ln)
	p.mu.Unlock()
	for {
		c, err := ln.Accept()
		if err != nil {
			select {
			case <-p.closed:
				return nil
			default:
			}
			return err
		}
		go p.handleConn(c)
	}
}

// handleConn reads the CONNECT, then either terminates TLS for a host with
// rules or tunnels the bytes as they are.
func (p *Proxy) handleConn(c net.Conn) {
	if !p.track(c) {
		return
	}
	keep := false
	defer func() {
		if !keep {
			p.untrack(c)
			c.Close()
		}
	}()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if !p.authorized(req.Header.Get("Proxy-Authorization")) {
		fmt.Fprint(c, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"box\"\r\nContent-Length: 0\r\n\r\n")
		return
	}
	if req.Method != http.MethodConnect {
		fmt.Fprint(c, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\n\r\n")
		return
	}
	target := req.Host
	if _, _, err := net.SplitHostPort(target); err != nil {
		fmt.Fprint(c, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
		return
	}
	if _, err := fmt.Fprint(c, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	// msb has already checked the host against the allowlist and resolved it:
	// CONNECT carries the IP. The name comes from the SNI of msb's own TLS,
	// which msb sends at once. On a port other than 443 the protocol may have
	// the server speak first (SMTP, SSH): such a client sends nothing, and the
	// connection is tunnelled after a short wait instead of the whole deadline.
	if _, port, _ := net.SplitHostPort(target); port != "443" {
		_ = c.SetReadDeadline(time.Now().Add(peekTimeout))
	}
	sni, prefix, _ := peekServerName(br)
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	in := &prefixConn{Conn: c, r: io.MultiReader(bytes.NewReader(prefix), br)}
	host := strings.ToLower(strings.TrimSuffix(sni, "."))
	rules, ok := p.opts.Hosts[host]
	if !ok || rules.Empty() {
		_ = c.SetDeadline(time.Time{})
		p.tunnel(in, target)
		return
	}
	leaf, err := p.opts.CA.Leaf(host)
	if err != nil {
		return
	}
	tc := tls.Server(in, &tls.Config{
		Certificates: []tls.Certificate{*leaf},
		// msb speaks HTTP/1.1 upstream (it offers no ALPN): one request at a time
		// per connection, each checked on its own.
		NextProtos: []string{"http/1.1"},
		MinVersion: tls.VersionTLS12,
	})
	if err := tc.Handshake(); err != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})
	keep = true
	select {
	case p.conns <- &mitmConn{Conn: tc, raw: c, p: p, host: host, target: target, rules: rules}:
	case <-p.closed:
		tc.Close()
	}
}

func (p *Proxy) authorized(header string) bool {
	enc, ok := strings.CutPrefix(header, "Basic ")
	if !ok {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return false
	}
	user, pass, _ := strings.Cut(string(raw), ":")
	return user == User && p.opts.Password != "" &&
		subtle.ConstantTimeCompare([]byte(pass), []byte(p.opts.Password)) == 1
}

// serveHTTP checks one request on an intercepted connection and forwards it.
func (p *Proxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	mc := r.Context().Value(connKey{}).(*mitmConn)
	if reason := p.check(mc, r); reason != "" {
		p.refuse(w, r, mc.host, reason)
		return
	}
	transport, err := p.transport(mc)
	if err != nil {
		http.Error(w, "box: прокси правил: "+err.Error(), http.StatusBadGateway)
		return
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "https"
			pr.Out.URL.Host = pr.In.Host
			pr.Out.Host = pr.In.Host
		},
		Transport:     transport,
		FlushInterval: -1, // streamed answers (LLM, logs) go through as they come
		ErrorLog:      log.New(io.Discard, "", 0),
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, fmt.Sprintf("box: прокси правил не дошёл до %s: %v", mc.host, err), http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

// check returns why the request is refused, or "".
func (p *Proxy) check(mc *mitmConn, r *http.Request) string {
	// msb blocks a Host that differs from the SNI; the rules are keyed by SNI, so check again.
	if h := hostOnly(r.Host); h != mc.host {
		return fmt.Sprintf("Host %q не совпадает с именем сервера %q", h, mc.host)
	}
	if reason := mc.rules.DecideRequest(r.Method, r.URL.Path, r.Header.Get("Content-Type")); reason != "" {
		return reason
	}
	// Rules for any method see the request the same whatever it turns into;
	// only a rule that names methods and matches this path needs the body read.
	if mc.rules.overrideMatters(r.URL.Path) {
		overrides, err := methodOverride(r)
		if err != nil {
			return err.Error()
		}
		for _, m := range overrides {
			if reason := mc.rules.DecideRequest(m, r.URL.Path, r.Header.Get("Content-Type")); reason != "" {
				return reason
			}
		}
	}
	return ""
}

// Rails (and so GitLab) turns POST into another method by the
// X-HTTP-Method-Override header or a _method form field (Rack::MethodOverride).
// A rule against DELETE must see that DELETE too.
const maxFormBody = 16 << 20

// methodOverride returns every method a POST may turn into on the server. It
// reads the body as leniently as Rack does, and refuses what it cannot read to
// the end: a form it misparses would carry a DELETE past the rules.
func methodOverride(r *http.Request) ([]string, error) {
	if r.Method != http.MethodPost {
		return nil, nil
	}
	var out []string
	for _, h := range []string{"X-HTTP-Method-Override", "X-HTTP-Method", "X-Method-Override"} {
		for _, v := range r.Header.Values(h) {
			for _, m := range strings.Split(v, ",") {
				if m = strings.TrimSpace(m); m != "" {
					out = append(out, strings.ToUpper(m))
				}
			}
		}
	}
	out = append(out, formValues(r.URL.RawQuery, "_method")...)
	// Rack takes the media type as what comes before the first ";" or ",", and
	// parses a POST without Content-Type as a form too.
	header := r.Header.Get("Content-Type")
	ct := header
	if i := strings.IndexAny(ct, ";,"); i >= 0 {
		ct = ct[:i]
	}
	ct = strings.ToLower(strings.TrimSpace(ct))
	form := ct == "" || ct == "application/x-www-form-urlencoded"
	if !form && !strings.HasPrefix(ct, "multipart/") {
		return out, nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxFormBody+1))
	r.Body.Close()
	if err != nil {
		return nil, err
	}
	if len(body) > maxFormBody {
		return nil, fmt.Errorf("форма больше %d МБ: прокси правил не может проверить в ней _method", maxFormBody>>20)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if form {
		return append(out, formValues(string(body), "_method")...), nil
	}
	_, params, err := mime.ParseMediaType(header)
	if err != nil || params["boundary"] == "" {
		return nil, fmt.Errorf("Content-Type формы multipart не разбирается (%q): прокси правил не может проверить в ней _method", header)
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := mr.NextPart()
		// A bare io.EOF only after the closing boundary; a cut-off form gives a
		// wrapped one, and a part the reader never reached could hold _method.
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("форма multipart не разбирается (%v): прокси правил не может проверить в ней _method", err)
		}
		// FormName gives "" for a header it cannot parse, where Rack may still find a name.
		_, disp, err := mime.ParseMediaType(part.Header.Get("Content-Disposition"))
		if err != nil {
			return nil, fmt.Errorf("часть формы multipart без разборчивого Content-Disposition: прокси правил не может проверить в ней _method")
		}
		if disp["name"] == "_method" {
			v, _ := io.ReadAll(io.LimitReader(part, 64))
			out = append(out, strings.ToUpper(strings.TrimSpace(string(v))))
		}
	}
}

// formValues returns every value of key in a urlencoded string. Pairs are split
// at "&" and ";" (older Rack takes both), spaces before a key are dropped as
// Rack drops them, and a pair Go's url.ParseQuery would drop for a bad escape
// is kept as it is.
func formValues(s, key string) []string {
	var out []string
	for _, pair := range strings.FieldsFunc(s, func(c rune) bool { return c == '&' || c == ';' }) {
		k, v, _ := strings.Cut(strings.TrimLeft(pair, " "), "=")
		if unescape(k) == key {
			out = append(out, strings.ToUpper(strings.TrimSpace(unescape(v))))
		}
	}
	return out
}

func unescape(s string) string {
	if u, err := url.QueryUnescape(s); err == nil {
		return u
	}
	return strings.ReplaceAll(s, "+", " ")
}

// refuse answers 403 with a body the agent can read and logs the request.
// The query string is left out of the log: it may carry data or a placeholder.
func (p *Proxy) refuse(w http.ResponseWriter, r *http.Request, host, reason string) {
	p.denied.Add(1)
	if p.opts.Log != nil {
		p.logMu.Lock()
		fmt.Fprintf(p.opts.Log, "%s %s %s %s %s запрещено: %s\n",
			time.Now().Format(time.RFC3339), p.opts.Session, host, r.Method, oneLine(r.URL.EscapedPath()), reason)
		p.logMu.Unlock()
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Box-Policy", "denied")
	w.WriteHeader(http.StatusForbidden)
	fmt.Fprintf(w, "box: запрос %s %s к %s запрещён правилом песочницы: %s.\n"+
		"Это ограничение box, а не ошибка сервера: повторять запрос бесполезно.\n", r.Method, r.URL.Path, host, reason)
}

func oneLine(s string) string {
	return strings.NewReplacer("\n", "%0A", "\r", "%0D", " ", "%20").Replace(s)
}

// transport returns the upstream transport for an intercepted connection. It
// dials the address msb resolved and checks the server certificate by name.
// The service's own CA must be there: without it the server would fail as an
// unknown authority, which names neither the file nor the cause.
func (p *Proxy) transport(mc *mitmConn) (http.RoundTripper, error) {
	key := mc.host + "|" + mc.target
	p.mu.Lock()
	defer p.mu.Unlock()
	if t, ok := p.transports[key]; ok {
		return t, nil
	}
	roots := p.opts.Roots
	if roots == nil {
		roots, _ = x509.SystemCertPool()
		if roots == nil {
			roots = x509.NewCertPool()
		}
	}
	roots = roots.Clone()
	if ca := mc.rules.UpstreamCA; ca != "" {
		data, err := os.ReadFile(ca)
		if err == nil && !roots.AppendCertsFromPEM(data) {
			err = errors.New("в файле нет сертификатов PEM")
		}
		if err != nil {
			return nil, fmt.Errorf("CA %s для %s (upstream_ca) не читается: %v — без него сервер не проверить", ca, mc.host, err)
		}
	}
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	target := mc.target
	t := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", target)
		},
		TLSClientConfig:     &tls.Config{ServerName: mc.host, RootCAs: roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 30 * time.Second,
		// Accept-Encoding goes to the server as msb sent it, and the answer comes back as is.
		DisableCompression:  true,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
	}
	p.transports[key] = t
	return t, nil
}

func hostOnly(hostport string) string {
	h := hostport
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

// peekTimeout is how long a connection to a port other than 443 may stay
// silent before it is tunnelled without a server name.
const peekTimeout = 2 * time.Second

// tunnel copies bytes both ways between msb and the target.
func (p *Proxy) tunnel(in net.Conn, target string) {
	up, err := net.DialTimeout("tcp", target, 30*time.Second)
	if err != nil || !p.track(up) {
		return
	}
	defer func() {
		p.untrack(up)
		up.Close()
	}()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(up, in)
		if tc, ok := up.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		close(done)
	}()
	_, _ = io.Copy(in, up)
	if pc, ok := in.(*prefixConn); ok {
		if tc, ok := pc.Conn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}
	<-done
}

var errPeeked = errors.New("peeked")

// peekServerName reads the TLS ClientHello and returns its server name and the
// bytes read, to be replayed. Anything that is not TLS gives an empty name.
func peekServerName(r *bufio.Reader) (string, []byte, error) {
	var buf bytes.Buffer
	var name string
	err := tls.Server(readOnlyConn{io.TeeReader(r, &buf)}, &tls.Config{
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			name = h.ServerName
			return nil, errPeeked
		},
	}).Handshake()
	if name == "" && !errors.Is(err, errPeeked) {
		return "", buf.Bytes(), err
	}
	return name, buf.Bytes(), nil
}

// readOnlyConn feeds the ClientHello to crypto/tls without letting it answer.
type readOnlyConn struct{ r io.Reader }

func (c readOnlyConn) Read(p []byte) (int, error)     { return c.r.Read(p) }
func (readOnlyConn) Write(p []byte) (int, error)      { return 0, io.ErrClosedPipe }
func (readOnlyConn) Close() error                     { return nil }
func (readOnlyConn) LocalAddr() net.Addr              { return nil }
func (readOnlyConn) RemoteAddr() net.Addr             { return nil }
func (readOnlyConn) SetDeadline(time.Time) error      { return nil }
func (readOnlyConn) SetReadDeadline(time.Time) error  { return nil }
func (readOnlyConn) SetWriteDeadline(time.Time) error { return nil }

// prefixConn replays the peeked bytes before the rest of the connection.
type prefixConn struct {
	net.Conn
	r io.Reader
}

func (c *prefixConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// mitmConn is an intercepted connection with what the handler needs to know.
type mitmConn struct {
	net.Conn
	raw    net.Conn // msb's connection under the TLS, in Proxy.live
	p      *Proxy
	host   string // from SNI
	target string // address from CONNECT
	rules  Host
}

// Close is called by the HTTP server, or by the reverse proxy for a hijacked
// (WebSocket) connection: either way it leaves Proxy.live.
func (m *mitmConn) Close() error {
	m.p.untrack(m.raw)
	return m.Conn.Close()
}

type connKey struct{}

// chanListener hands intercepted connections to the http.Server.
type chanListener struct{ p *Proxy }

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.p.conns:
		return c, nil
	case <-l.p.closed:
		return nil, net.ErrClosed
	}
}
func (l *chanListener) Close() error { return nil }
func (l *chanListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}
}
