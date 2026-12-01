package keychain

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

// Writes to the login keychain, so it runs only on request:
//
//	BOX_KEYCHAIN_TEST=1 go test ./internal/keychain
func TestSetUpdatesInPlace(t *testing.T) {
	if os.Getenv("BOX_KEYCHAIN_TEST") == "" {
		t.Skip("BOX_KEYCHAIN_TEST не задан")
	}
	name := fmt.Sprintf("box-test-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = Delete(name) })
	if _, err := Get(name); !errors.Is(err, ErrNotFound) {
		t.Fatalf("до записи: %v", err)
	}
	for _, v := range []string{"one", "two", "three"} {
		if err := Set(name, v); err != nil {
			t.Fatalf("Set(%q): %v", v, err)
		}
		if got, err := Get(name); err != nil || got != v {
			t.Fatalf("Get после Set(%q) = %q, %v", v, got, err)
		}
	}
}
