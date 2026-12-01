package dns

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestUnitFile(t *testing.T) {
	unit, err := unitFile("/home/u/.box/bin/coredns", "/home/u/.box/dns/Corefile", "/home/u/.box/logs/dns.log")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`ExecStart="/home/u/.box/bin/coredns" -conf "/home/u/.box/dns/Corefile"` + "\n",
		"Restart=always\n",
		"StandardOutput=append:/home/u/.box/logs/dns.log\n",
		"StandardError=append:/home/u/.box/logs/dns.log\n",
		"WantedBy=default.target\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("в unit-файле нет %q:\n%s", want, unit)
		}
	}

	// systemd would split on the space, expand $HOME and %h, and unescape quotes.
	unit, err = unitFile(`/home/a b/$HOME/%h/"q"/\x`, "/c", "/home/%u/dns.log")
	if err != nil {
		t.Fatal(err)
	}
	if want := `ExecStart="/home/a b/$$HOME/%%h/\"q\"/\\x" -conf "/c"`; !strings.Contains(unit, want) {
		t.Errorf("нет %q:\n%s", want, unit)
	}
	if want := "append:/home/%%u/dns.log\n"; !strings.Contains(unit, want) {
		t.Errorf("нет %q:\n%s", want, unit)
	}
	if _, err := unitFile("/bin/coredns\nExecStartPre=/bin/sh", "/c", "/l"); err == nil {
		t.Error("перевод строки в пути дописал бы в unit свою строку")
	}
}

func TestUnitPath(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	t.Setenv("XDG_CONFIG_HOME", "")
	if got, want := unitPath(), "/home/u/.config/systemd/user/box-dns.service"; got != want {
		t.Errorf("unitPath() = %s, ожидалось %s", got, want)
	}
	t.Setenv("XDG_CONFIG_HOME", "/cfg")
	if got, want := unitPath(), filepath.Join("/cfg", "systemd", "user", "box-dns.service"); got != want {
		t.Errorf("unitPath() = %s, ожидалось %s", got, want)
	}
}

func TestStartUnit(t *testing.T) {
	orig := systemctl
	t.Cleanup(func() { systemctl = orig })
	var calls []string
	fail := ""
	systemctl = func(args ...string) error {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == fail {
			return errors.New("systemctl --user " + args[0] + ": Failed to connect to bus: No medium found")
		}
		return nil
	}
	if err := startUnit(); err != nil {
		t.Fatal(err)
	}
	if want := []string{"daemon-reload", "enable box-dns.service", "restart box-dns.service"}; !slices.Equal(calls, want) {
		t.Errorf("вызовы systemctl: %q, ожидалось %q", calls, want)
	}
	calls, fail = nil, "daemon-reload"
	err := startUnit()
	if err == nil || !strings.Contains(err.Error(), "loginctl enable-linger") {
		t.Errorf("без пользовательского systemd: %v", err)
	}
	if len(calls) != 1 {
		t.Errorf("после ошибки продолжил: %q", calls)
	}
}
