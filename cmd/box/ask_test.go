package main

import (
	"os"
	"testing"
)

// withStdin runs f with stdin carrying input, closed after it.
func withStdin(t *testing.T, input string, f func()) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	w.WriteString(input)
	w.Close()
	old := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = old; r.Close() }()
	f()
}

// The end of input is no answer: Enter takes the default, Ctrl-D or a closed
// pipe must not save a default agent.
func TestConfirmTreatsEOFAsNo(t *testing.T) {
	for input, want := range map[string]bool{"": false, "y": false, "\n": true, "y\n": true, "n\n": false} {
		withStdin(t, input, func() {
			if got := confirm("?"); got != want {
				t.Errorf("ввод %q: %v, ожидалось %v", input, got, want)
			}
		})
	}
}

func TestChooseAgentWithoutAnswerKeepsDefault(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := testConfig(t)
	none := func(string) agentState { return agentState{} }
	if got, save := chooseAgent(cfg, "claude", none, func(string) string { return noAnswer }); got != "claude" || save {
		t.Errorf("без ответа: %s save=%v", got, save)
	}
	one := func(n string) agentState { return agentState{ready: n == "codex"} }
	if got, save := chooseAgent(cfg, "claude", one, func(string) string { return noAnswer }); got != "claude" || save {
		t.Errorf("без ответа на «запускать codex?»: %s save=%v", got, save)
	}
}
