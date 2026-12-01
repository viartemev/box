package main

import (
	"os"
	"syscall"
	"unsafe"
)

// isTerminal reports whether stdin is a terminal. A character device is not
// enough: /dev/null is one too, and `box … </dev/null` would then take the
// empty answer of every question for a "yes" (ask, confirm). Only a device
// that answers the termios ioctl is a terminal.
func isTerminal() bool { return terminal(os.Stdin) }

func terminal(f *os.File) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), ioctlGetTermios, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}
