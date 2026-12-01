//go:build (!darwin || !cgo) && !linux

package keychain

import (
	"errors"
	"runtime"
	"strings"
	"testing"
)

// Without a real keychain every call must fail loudly: a darwin binary built
// without cgo would otherwise look as if nobody had logged in.
func TestUnsupportedFailsEveryCall(t *testing.T) {
	_, getErr := Get("x")
	_, existsErr := Exists("x")
	for name, err := range map[string]error{
		"Set":    Set("x", "v"),
		"Get":    getErr,
		"Delete": Delete("x"),
		"Exists": existsErr,
	} {
		if !errors.Is(err, errUnsupported) {
			t.Errorf("%s: %v, ожидали errUnsupported", name, err)
		}
	}
	if runtime.GOOS == "darwin" && !strings.Contains(errUnsupported.Error(), "cgo") {
		t.Errorf("на macOS ошибка должна называть причину (cgo): %v", errUnsupported)
	}
}
