package dns

import (
	"strings"
	"testing"
)

func TestUnitFileIsLaunchAgent(t *testing.T) {
	plist, err := unitFile("/Users/u/.box/bin/coredns", "/Users/u/.box/dns/Corefile", "/Users/u/.box/logs/dns.log")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"<key>Label</key><string>dev.box.dns</string>",
		"<string>/Users/u/.box/bin/coredns</string>\n\t\t<string>-conf</string>\n\t\t<string>/Users/u/.box/dns/Corefile</string>",
		"<key>KeepAlive</key><true/>",
		"<key>StandardErrorPath</key><string>/Users/u/.box/logs/dns.log</string>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("в plist нет %q:\n%s", want, plist)
		}
	}
	t.Setenv("HOME", "/Users/u")
	if got := unitPath(); got != "/Users/u/Library/LaunchAgents/dev.box.dns.plist" {
		t.Errorf("unitPath() = %s", got)
	}
}
