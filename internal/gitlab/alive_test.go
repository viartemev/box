package gitlab

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTokenAlive(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("PRIVATE-TOKEN") {
		case "good":
			w.Write([]byte(`{"id":1}`))
		case "revoked":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	if alive, err := TokenAlive(srv.Client(), host, "good"); err != nil || !alive {
		t.Errorf("good: alive=%v err=%v", alive, err)
	}
	if alive, err := TokenAlive(srv.Client(), host, "revoked"); err != nil || alive {
		t.Errorf("revoked: alive=%v err=%v", alive, err)
	}
	// A broken GitLab is not a revoked token.
	if _, err := TokenAlive(srv.Client(), host, "x"); err == nil {
		t.Error("502: ожидалась ошибка, а не «токен мёртв»")
	}
}
