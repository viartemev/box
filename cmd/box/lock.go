package main

import (
	"os"
	"path/filepath"
	"syscall"
)

// Lock makes kcStore a codex.Locker: one box process at a time refreshes the
// Codex login. The lock is released when the file is closed.
func (kcStore) Lock() (func(), error) {
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(stateDir(), "codex.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}
