package dns

import (
	"os"
	"path/filepath"
	"testing"
)

// A Homebrew keg keeps CoreDNS in libexec, and the keg path changes with the
// version: box must reach it through opt/box, because the resolver's LaunchAgent
// holds that path across upgrades.
func TestKegCoreDNS(t *testing.T) {
	prefix := t.TempDir()
	libexec := filepath.Join(prefix, "Cellar", "box", "0.1.5", "libexec")
	if err := os.MkdirAll(libexec, 0o755); err != nil {
		t.Fatal(err)
	}
	coredns := filepath.Join(libexec, "coredns")
	if err := os.WriteFile(coredns, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, want := kegCoreDNSFrom(filepath.Join(libexec, "box-bin")), filepath.Join(prefix, "opt", "box", "libexec", "coredns"); got != want {
		t.Errorf("keg: %q, ждали %q", got, want)
	}
	// Без coredns рядом — пусто: box скажет, что его нет, вместо чужого пути.
	if got := kegCoreDNSFrom(filepath.Join(prefix, "elsewhere", "box-bin")); got != "" {
		t.Errorf("без coredns рядом: %q", got)
	}
	// Обычная сборка из клона: coredns рядом с бинарём, без Cellar.
	plain := t.TempDir()
	os.WriteFile(filepath.Join(plain, "coredns"), []byte("x"), 0o755)
	if got, want := kegCoreDNSFrom(filepath.Join(plain, "box")), filepath.Join(plain, "coredns"); got != want {
		t.Errorf("сборка из клона: %q, ждали %q", got, want)
	}
}

// Box's own binary in a keg: CoreDNS from libexec, not from a symlink in var/,
// which is outside the keg and breaks a bottle.
func TestCoreDNSBinPrefersBoxHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("BOX_HOME", home)
	want := filepath.Join(home, "bin", "coredns")
	os.MkdirAll(filepath.Dir(want), 0o755)
	os.WriteFile(want, []byte("x"), 0o755)
	if got := coreDNSBin(); got != want {
		t.Errorf("BOX_HOME: %q, ждали %q", got, want)
	}
}
