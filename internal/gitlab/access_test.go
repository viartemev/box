package gitlab

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestMergeRights(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Header.Get("PRIVATE-TOKEN") != "agent":
			w.WriteHeader(http.StatusUnauthorized)
		case r.URL.Path == "/api/v4/user":
			w.Write([]byte(`{"username":"agent-dev","is_admin":true}`))
		case r.URL.Path == "/api/v4/projects" && r.URL.Query().Get("min_access_level") == "40" && r.URL.Query().Get("membership") == "true":
			w.Write([]byte(`[{"path_with_namespace":"ecom/backend"},{"path_with_namespace":"agent-dev/fork"},{"path_with_namespace":"agents/forks/svc"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	projects, admin, err := MergeRights(srv.Client(), host, "agent", "agents/forks")
	if err != nil || !admin || !slices.Equal(projects, []string{"ecom/backend"}) {
		t.Errorf("projects=%v admin=%v err=%v", projects, admin, err)
	}
	if _, _, err := MergeRights(srv.Client(), host, "wrong"); err == nil {
		t.Error("401: ожидалась ошибка")
	}
}
