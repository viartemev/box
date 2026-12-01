//go:build !unix

package auth

import "os/exec"

// ownGroup: without process groups only the command itself is killed on timeout.
func ownGroup(*exec.Cmd) {}
