package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"box/internal/deps"
)

// MsbVersion is the microsandbox release box was checked with, from deps.lock:
// install.sh installs the same one. Token substitution is msb's code: a bug
// there is a leak, so a new version comes in on purpose, after ./selftest.sh.
var MsbVersion = deps.Get("MSB_VERSION")

// InstalledMsbVersion asks msb for its version ("msb 0.7.14" → "0.7.14").
func InstalledMsbVersion() (string, error) {
	msb, err := Msb()
	if err != nil {
		return "", err
	}
	out, err := exec.Command(msb, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("msb --version: %w", err)
	}
	return parseMsbVersion(string(out))
}

func parseMsbVersion(out string) (string, error) {
	f := strings.Fields(out)
	if len(f) == 0 {
		return "", errors.New("msb --version: пустой ответ")
	}
	return strings.TrimPrefix(f[len(f)-1], "v"), nil
}

// CheckMsbVersion reports an msb other than the pinned one.
func CheckMsbVersion(installed string) error {
	if installed == MsbVersion {
		return nil
	}
	return fmt.Errorf("установлен microsandbox %s, а box проверен с %s: подмена токенов в другой версии не проверена. "+
		"Проверенную ставит ./install.sh; новую версию берите только после ./selftest.sh", installed, MsbVersion)
}

// CheckMsbFiles compares the installed msb and libkrunfw with the pinned
// sha256: the version string alone is what any binary can print. It hashes
// tens of megabytes, so it is for box doctor, not for every session.
func CheckMsbFiles() error {
	bin := filepath.Join(MsbHome(), "bin", "msb")
	if used, err := Msb(); err != nil {
		return err
	} else if used != bin {
		return fmt.Errorf("box запускает %s, а не %s, который ставит ./install.sh", used, bin)
	}
	lib := deps.For("MSB_LIBKRUNFW")
	if lib == "" {
		return fmt.Errorf("для платформы %s нет закреплённых sha256", deps.Platform())
	}
	for path, want := range map[string]string{
		bin:                                  deps.For("MSB_BIN_SHA256"),
		filepath.Join(MsbHome(), "lib", lib): deps.For("MSB_LIBKRUNFW_SHA256"),
	} {
		got, err := fileSHA256(path)
		if err != nil {
			return err
		}
		if got != want {
			return fmt.Errorf("%s не тот, что закреплён в box (sha256 %s…, ожидался %s…): переустановите ./install.sh", path, got[:12], want[:12])
		}
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
