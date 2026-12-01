package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

// A package install (Homebrew) keeps msb next to box, and microsandbox refuses to
// run from a shared prefix: the files land in MsbHome with the install.sh layout.
func TestEnsureMsbFrom(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MSB_HOME", "")
	src := t.TempDir()
	for name, body := range map[string]string{"msb": "msb", "libkrunfw.5.dylib": "lib", "coredns": "dns"} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	copied, err := ensureMsbFrom(src)
	if err != nil || !copied {
		t.Fatalf("копирование: %v %v", copied, err)
	}
	msbHome := filepath.Join(home, ".microsandbox")
	for _, want := range []string{"bin/msb", "lib/libkrunfw.5.dylib"} {
		if _, err := os.Stat(filepath.Join(msbHome, want)); err != nil {
			t.Errorf("%s: %v", want, err)
		}
	}
	// The aliases microsandbox and install.sh expect.
	for link, target := range map[string]string{"bin/microsandbox": "msb", "lib/libkrunfw.dylib": "libkrunfw.5.dylib"} {
		got, err := os.Readlink(filepath.Join(msbHome, link))
		if err != nil || got != target {
			t.Errorf("%s → %q %v, ждали %q", link, got, err, target)
		}
	}
	// CoreDNS is not microsandbox: it stays with box.
	if _, err := os.Stat(filepath.Join(msbHome, "bin", "coredns")); err == nil {
		t.Error("coredns скопирован в MSB home")
	}
	// 0700: microsandbox wants a root other accounts cannot write.
	for _, dir := range []string{"bin", "lib"} {
		fi, err := os.Stat(filepath.Join(msbHome, dir))
		if err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", dir, fi.Mode().Perm(), err)
		}
	}
	// Second run: nothing to do, the install.sh layout is already there.
	if copied, err := ensureMsbFrom(src); err != nil || copied {
		t.Errorf("повторно: %v %v", copied, err)
	}
	// Not a package install: no msb next to box, nothing happens.
	if copied, err := ensureMsbFrom(t.TempDir()); err != nil || copied {
		t.Errorf("без msb: %v %v", copied, err)
	}
}

// msb without libkrunfw beside it is a broken package: say so, do not half-install.
func TestEnsureMsbFromWithoutLibkrunfw(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MSB_HOME", "")
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "msb"), []byte("msb"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureMsbFrom(src); err == nil {
		t.Error("поставлен без libkrunfw")
	}
	if _, err := os.Stat(filepath.Join(home, ".microsandbox")); err == nil {
		t.Error("каталог создан при ошибке")
	}
}
