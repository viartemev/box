//go:build (!darwin || !cgo) && !linux

package keychain

import (
	"errors"
	"runtime"
)

// box runs on macOS and Linux; elsewhere, and in any build without cgo, the
// package compiles (for CI and tests of the platform-independent parts) but
// stores nothing. A darwin build without cgo must not look like it works:
// every call fails and says how to rebuild.
var errUnsupported = func() error {
	if runtime.GOOS == "darwin" {
		return errors.New("keychain: box собран без cgo (CGO_ENABLED=0), Keychain недоступен. Пересоберите через install.sh: нужны Xcode Command Line Tools")
	}
	return errors.New("keychain: поддерживается только macOS и Linux")
}()

const storeName = "Keychain"

func Set(name, value string) error { return errUnsupported }

func Get(name string) (string, error) { return "", errUnsupported }

func Delete(name string) error { return errUnsupported }

func Exists(name string) (bool, error) { return false, errUnsupported }

func Available() error { return errUnsupported }
