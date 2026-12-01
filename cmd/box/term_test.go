package main

import (
	"os"
	"testing"
)

// /dev/null is a character device but not a terminal: questions must not be
// answered "yes" by its empty input.
func TestDevNullIsNotTerminal(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = old }()
	if isTerminal() {
		t.Fatal("/dev/null принят за терминал")
	}
}
