package main

import (
	"net/http"
	"testing"
	"time"

	"box/internal/config"
	"box/internal/gitlab"
)

// box login of a rotated token waits for a rotation in progress: otherwise
// the rotation would revoke the token just typed in, or overwrite it.
func TestLoginWaitsForRotation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := &config.Config{Services: map[string]config.Service{
		"gitlab": {Host: "gitlab.test", DNS: "public", Secret: "gitlab", Rotate: "gitlab-pat"},
	}}
	// The public host goes through the default client: answer from memory.
	old := http.DefaultTransport
	http.DefaultTransport = fakeHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"username":"agent-ivanov"}`))
	})).Transport
	defer func() { http.DefaultTransport = old }()

	unlock, err := gitlab.LockRotation(stateDir())
	if err != nil {
		t.Fatal(err)
	}
	stored := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- storeLogin(cfg, "gitlab", "agent", func(_, v string) error { stored <- v; return nil })
	}()
	select {
	case err := <-done:
		t.Fatalf("box login не ждал ротацию: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	unlock()
	if err := <-done; err != nil || <-stored != "agent" {
		t.Errorf("после ротации: %v", err)
	}
}
