package main

import (
	"box/internal/config"
	"os"
	"strings"
	"testing"
)

func TestHelpBeforeConfiguration(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := os.MkdirAll(config.Dir(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.Dir()+"/box.yaml", []byte("["), 0600); err != nil {
		t.Fatal(err)
	}
	for _, topic := range strings.Fields("ask task login logout setup images doctor exec machine pi agents catalog add rm tools service state project profile mcp clean ps logs shell rotate upgrade version") {
		var want string
		for _, args := range [][]string{{"help", topic}, {topic, "--help"}, {topic, "-h"}, {topic, "help"}} {
			got := captureStdout(t, func() error { return run(args) })
			if !strings.Contains(got, "box "+topic) || (want != "" && got != want) {
				t.Fatalf("%v: %q", args, got)
			}
			if topic == "task" && !strings.Contains(got, "--timeout") {
				t.Fatal(got)
			}
			want = got
		}
	}
}
