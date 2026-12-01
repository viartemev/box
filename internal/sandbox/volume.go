package sandbox

import (
	"os"
	"path/filepath"
	"syscall"
)

// lockVolume takes the lock of a msb disk volume, or returns nil if another
// box process holds it. msb attaches a disk volume to one VM at a time and
// refuses to start a second one with it, so a session must not even try.
// Closing the file drops the lock; the process exiting drops it too.
//
// The lock follows the box process, not the VM: if box dies (kill -9) while
// msb keeps the VM up, the next session takes the volume and msb refuses to
// start it. That fails closed — no second VM gets the volume — and is why
// background tasks (-d), which outlive box, take no volume at all. Holding the
// lock for the VM would need msb to say which volumes are attached.
func lockVolume(stateDir, name string) (*os.File, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(stateDir, name+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, nil
	}
	return f, nil
}
