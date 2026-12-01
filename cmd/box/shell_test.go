package main

import (
	"strings"
	"testing"
)

func TestPickShell(t *testing.T) {
	one := []string{"box-box-101010-00ff"}
	two := []string{"box-box-101010-00ff", "box-ask-111111-0a0a"}
	done := []string{"box-task-121212-0b0b"}
	for _, tc := range []struct {
		name             string
		stopped, running []string
		want, err        string
	}{
		{"", done, one, "box-box-101010-00ff", ""},
		{"", done, nil, "", "нет идущих"},
		{"", nil, two, "", "box-ask-111111-0a0a"}, // the list to choose from
		{"box-ask-111111-0a0a", done, two, "box-ask-111111-0a0a", ""},
		{"box-task-121212-0b0b", done, two, "", "box logs box-task-121212-0b0b"},
		{"box-box-000000-0000", done, two, "", "нет песочницы"},
	} {
		got, err := pickShell(tc.name, tc.stopped, tc.running)
		if got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.name, got, tc.want)
		}
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%q: ошибка %v, ждали %q", tc.name, err, tc.err)
		}
	}
}

// machines and foreign sandboxes are refused before msb is asked anything.
func TestShellOnlySessions(t *testing.T) {
	for _, name := range []string{"box-machine-abc", "my-sandbox"} {
		if err := shell([]string{name}); err == nil || !strings.Contains(err.Error(), "не песочница сессии") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
