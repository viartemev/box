//go:build darwin && cgo

package keychain

import (
	"strings"
	"testing"
)

// A name C cannot carry is refused before Security.framework sees it: invalid
// UTF-8 would make a NULL CFString, a NUL byte another entry's name.
func TestInvalidNamesRefused(t *testing.T) {
	for _, name := range []string{"\xff\xfe", "gitlab\x00x", ""} {
		if err := Set(name, "v"); err == nil || !strings.Contains(err.Error(), "недопустимое имя") {
			t.Errorf("Set(%q): %v", name, err)
		}
		if _, err := Get(name); err == nil || !strings.Contains(err.Error(), "недопустимое имя") {
			t.Errorf("Get(%q): %v", name, err)
		}
		if _, err := Exists(name); err == nil {
			t.Errorf("Exists(%q): нет ошибки", name)
		}
		if err := Delete(name); err == nil {
			t.Errorf("Delete(%q): нет ошибки", name)
		}
	}
}
