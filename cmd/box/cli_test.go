package main

import (
	"flag"
	"slices"
	"strings"
	"testing"
)

func TestParseFlags(t *testing.T) {
	newFS := func() (*flag.FlagSet, *bool, *string, *int) {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		return fs, fs.Bool("d", false, ""), fs.String("repo", "", ""), fs.Int("n", 0, "")
	}
	for _, tc := range []struct {
		args []string
		pos  []string
		d    bool
		repo string
		n    int
	}{
		{[]string{"почини", "-d", "--repo", "g/p"}, []string{"почини"}, true, "g/p", 0},
		{[]string{"-d", "a", "--repo=g/p", "b", "-n", "5"}, []string{"a", "b"}, true, "g/p", 5},
		{[]string{"a", "--", "-d", "--repo"}, []string{"a", "-d", "--repo"}, false, "", 0},
		{[]string{"-", "--d=false"}, []string{"-"}, false, "", 0},
	} {
		fs, d, repo, n := newFS()
		pos, err := parseFlags(fs, tc.args, -1)
		if err != nil || !slices.Equal(pos, tc.pos) || *d != tc.d || *repo != tc.repo || *n != tc.n {
			t.Errorf("%v: %v %v d=%v repo=%q n=%d", tc.args, pos, err, *d, *repo, *n)
		}
	}
	for _, tc := range []struct {
		args []string
		max  int
		want string
	}{
		{[]string{"--rpeo", "g/p"}, -1, "нет флага --rpeo; возможно, --repo?"},
		{[]string{"--zzz"}, -1, "нет флага --zzz"},
		{[]string{"--repo"}, -1, "флагу --repo нужно значение"},
		{[]string{"-n", "x"}, -1, `-n "x": не то значение`},
		{[]string{"a", "b"}, 1, `лишний аргумент "b"`},
		{[]string{"a", "--help"}, -1, flag.ErrHelp.Error()},
	} {
		fs, _, _, _ := newFS()
		if _, err := parseFlags(fs, tc.args, tc.max); err == nil || err.Error() != tc.want {
			t.Errorf("%v: %v, ждали %q", tc.args, err, tc.want)
		}
	}
}

func TestSuggest(t *testing.T) {
	names := commandNames(commands())
	for word, want := range map[string]string{
		"sevice": "service", "servise": "service", "toosl": "tools", "lgos": "logs",
		"px": "ps", "taks": "task", "xyzzy": "", "a": "", "__sesion": "",
	} {
		if got := suggest(word, names); got != want {
			t.Errorf("%s: %q, ждали %q", word, got, want)
		}
	}
}

// Every command answers help, -h and --help the same way, with its own text.
func TestHelpEverywhere(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, args := range [][]string{
		{"-h"}, {"help"}, {"--docker", "-h"}, {"help", "--all"}, {"help", "service"},
		{"ask", "-h"}, {"task", "--help"}, {"exec", "-h"}, {"ps", "help"}, {"ps", "-n", "3", "-h"},
		{"logs", "--help"}, {"clean", "-h"}, {"upgrade", "-h"}, {"doctor", "-h"},
		{"service", "help"}, {"service", "add", "x", "--help"}, {"tools", "-h"},
		{"machine", "up", "-h"}, {"setup", "--help"}, {"images", "build", "-h"}, {"state", "help"},
	} {
		var err error
		out := captureStdout(t, func() error { err = run(args); return nil })
		if err != nil || !strings.HasPrefix(out, "box") || strings.Contains(out, "Usage of") {
			t.Errorf("%v: %v\n%s", args, err, out)
		}
	}
	out := captureStdout(t, func() error { return run([]string{"service", "-h"}) })
	if !strings.Contains(out, "box service add") {
		t.Errorf("box service -h — не своя справка:\n%s", out)
	}
}

func TestUnknownSubcommand(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for args, want := range map[string]string{
		"service lst":   "нет команды box service lst; возможно, box service list?",
		"tools ad x":    "возможно, box tools add?",
		"machine stat":  "box machine help",
		"lgos -f box-1": "возможно, box logs?",
		"help sevice":   "возможно, box service?",
	} {
		if err := run(strings.Fields(args)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("box %s: %v, ждали %q", args, err, want)
		}
	}
	if err := run([]string{"sevice", "list"}); err == nil || !strings.Contains(err.Error(), "возможно, box service?") {
		t.Errorf("box sevice list: %v", err)
	}
}
