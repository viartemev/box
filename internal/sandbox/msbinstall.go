package sandbox

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// EnsureMsb installs microsandbox into MsbHome when box itself did not come from
// install.sh — a Homebrew keg has msb and libkrunfw next to the box binary, but
// microsandbox refuses to run from a prefix other accounts can write to
// ("catalog ancestor ... permits path substitution"). So the files are copied
// into the user's own directory, the same layout install.sh produces:
//
//	<msb home>/bin/msb, <msb home>/bin/microsandbox → msb
//	<msb home>/lib/libkrunfw.5.dylib, <msb home>/lib/libkrunfw.dylib → it
//
// Nothing happens when msb is already there, which is the install.sh case, and
// when box was built from a clone without a microsandbox next to it.
func EnsureMsb() (bool, error) {
	exe, err := os.Executable()
	if err != nil {
		return false, nil
	}
	return ensureMsbFrom(filepath.Dir(exe))
}

// ensureMsbFrom is EnsureMsb for a directory that holds msb and libkrunfw: box
// itself when it came from a package, a test directory otherwise.
func ensureMsbFrom(src string) (bool, error) {
	if _, err := os.Stat(filepath.Join(MsbHome(), "bin", "msb")); err == nil {
		return false, nil
	}
	msb := filepath.Join(src, "msb")
	if _, err := os.Stat(msb); err != nil {
		return false, nil // not a package install: install.sh puts msb where box looks
	}
	libs, err := filepath.Glob(filepath.Join(src, "libkrunfw*"))
	if err != nil || len(libs) == 0 {
		return false, errors.New("рядом с box есть msb, но нет libkrunfw: переставьте box")
	}

	home := MsbHome()
	// 0700: microsandbox requires a root that other accounts cannot write.
	for _, dir := range []string{filepath.Join(home, "bin"), filepath.Join(home, "lib")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return false, err
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return false, err
		}
	}
	if err := copyFile(msb, filepath.Join(home, "bin", "msb"), 0o755); err != nil {
		return false, err
	}
	if err := symlink("msb", filepath.Join(home, "bin", "microsandbox")); err != nil {
		return false, err
	}
	darwin := false
	for _, lib := range libs {
		if strings.HasSuffix(lib, ".dylib") {
			darwin = true
		}
		if err := copyFile(lib, filepath.Join(home, "lib", filepath.Base(lib)), 0o644); err != nil {
			return false, err
		}
	}
	if darwin {
		if err := symlink("libkrunfw.5.dylib", filepath.Join(home, "lib", "libkrunfw.dylib")); err != nil {
			return false, err
		}
	}
	return true, nil
}

// copyFile writes src to dst: a fresh inode, because macOS caches the signature
// of a dylib per vnode and rewriting a running one in place breaks it.
func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// symlink replaces link with target, relative to the link's own directory.
func symlink(target, link string) error {
	if err := os.Remove(link); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Symlink(target, link); err != nil {
		return fmt.Errorf("ссылка %s: %w", link, err)
	}
	return nil
}
