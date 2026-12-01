//go:build darwin

package keychain

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// Writes to the login keychain, so it runs only on request:
//
//	BOX_KEYCHAIN_TEST=1 go test ./internal/keychain
func TestExistsDoesNotNeedValue(t *testing.T) {
	if os.Getenv("BOX_KEYCHAIN_TEST") == "" {
		t.Skip("BOX_KEYCHAIN_TEST не задан")
	}
	name := fmt.Sprintf("box-test-exists-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = Delete(name) })
	if ok, err := Exists(name); err != nil || ok {
		t.Fatalf("до записи: %v, %v", ok, err)
	}
	if err := Set(name, "v"); err != nil {
		t.Fatal(err)
	}
	if ok, err := Exists(name); err != nil || !ok {
		t.Fatalf("после записи: %v, %v", ok, err)
	}
}
