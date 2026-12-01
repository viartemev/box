package gitlab

import (
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dnsAnswering127 answers every A query with 127.0.0.1 (a stand-in for box's CoreDNS).
func dnsAnswering127(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			q := buf[:n]
			end := 12 // end of the question section (the query may carry an EDNS record after it)
			for end < n && q[end] != 0 {
				end += int(q[end]) + 1
			}
			end += 5 // root label + QTYPE + QCLASS
			qtype := int(q[end-4])<<8 | int(q[end-3])
			resp := append([]byte{}, q[:2]...)
			resp = append(resp, 0x81, 0x80, 0, 1, 0, 0, 0, 0, 0, 0) // response, 1 question
			resp = append(resp, q[12:end]...)
			if qtype == 1 { // A -> 127.0.0.1; other types get an empty answer
				resp[7] = 1
				resp = append(resp, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 127, 0, 0, 1)
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()
	return pc.LocalAddr().String()
}

func TestClientResolvesThroughBoxDNSAndTrustsCorpCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) }))
	defer srv.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o644); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(srv.URL)
	// "localhost" is the name in the httptest certificate; "gitlab.corp.test" is only known to the fake DNS.
	_, port, _ := net.SplitHostPort(u.Host)
	// the cert is valid for example.com and 127.0.0.1; use the IP name via DNS-less path to check the CA,
	// and an unknown name to check that the lookup goes through the given resolver.
	c := NewClient(dnsAnswering127(t), ca)
	if resp, err := c.Get("https://127.0.0.1:" + port + "/"); err != nil {
		t.Fatalf("корпоративный CA из файла не применился: %v", err)
	} else {
		resp.Body.Close()
	}
	// Name that the system resolver cannot know: the TLS name check fails
	// (certificate is for 127.0.0.1/example.com), but only after the name was resolved.
	_, err := c.Get("https://gitlab.corp.test:" + port + "/")
	if err == nil {
		t.Fatal("ожидалась ошибка проверки имени в сертификате")
	}
	if _, isLookup := err.(*url.Error); isLookup && containsNoSuchHost(err) {
		t.Fatalf("имя не разрешилось через заданный резолвер: %v", err)
	}
}

func containsNoSuchHost(err error) bool {
	return strings.Contains(err.Error(), "no such host") || strings.Contains(err.Error(), "server misbehaving")
}
