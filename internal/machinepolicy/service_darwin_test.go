package machinepolicy

import (
	"strings"
	"testing"
)

func TestUnitFileIsLaunchAgent(t *testing.T) {
	plist, err := unitFile("/Users/u/.box/bin/box", "/Users/u/.box/logs/machine-policy-proxy.log")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"<key>Label</key><string>dev.box.machine-policy</string>",
		"<string>/Users/u/.box/bin/box</string>\n\t\t<string>__machine-policy-proxy</string>",
		"<key>KeepAlive</key><true/>",
		"<key>StandardErrorPath</key><string>/Users/u/.box/logs/machine-policy-proxy.log</string>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("в plist нет %q:\n%s", want, plist)
		}
	}
	t.Setenv("HOME", "/Users/u")
	if got := unitPath(); got != "/Users/u/Library/LaunchAgents/dev.box.machine-policy.plist" {
		t.Errorf("unitPath() = %s", got)
	}
}
