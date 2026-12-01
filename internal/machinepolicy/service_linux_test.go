package machinepolicy

import (
	"strings"
	"testing"
)

func TestUnitFile(t *testing.T) {
	unit, err := unitFile("/home/a b/$HOME/%h/box", "/home/%u/machine-policy-proxy.log")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`ExecStart="/home/a b/$$HOME/%%h/box" __machine-policy-proxy` + "\n",
		"Restart=always\n",
		"StandardError=append:/home/%%u/machine-policy-proxy.log\n",
		"WantedBy=default.target\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("в unit-файле нет %q:\n%s", want, unit)
		}
	}
	if _, err := unitFile("/bin/box\nExecStartPre=/bin/sh", "/l"); err == nil {
		t.Error("перевод строки в пути дописал бы в unit свою строку")
	}
}
