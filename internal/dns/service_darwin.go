package dns

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/template"
)

const label = "dev.box.dns"

// ServiceName is how the user finds the resolver in the service manager.
const ServiceName = "LaunchAgent " + label

func unitPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist")
}

var plistTmpl = template.Must(template.New("plist").Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>{{.Label}}</string>
	<key>ProgramArguments</key>
	<array>
		<string>{{.Bin}}</string>
		<string>-conf</string>
		<string>{{.Corefile}}</string>
	</array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><true/>
	<key>StandardOutPath</key><string>{{.Log}}</string>
	<key>StandardErrorPath</key><string>{{.Log}}</string>
</dict>
</plist>
`))

// unitFile renders the LaunchAgent that keeps CoreDNS running.
func unitFile(bin, corefile, log string) (string, error) {
	var plist bytes.Buffer
	err := plistTmpl.Execute(&plist, map[string]string{
		"Label": label, "Bin": bin, "Corefile": corefile, "Log": log,
	})
	return plist.String(), err
}

// startUnit loads the LaunchAgent, or restarts it if it is already loaded.
func startUnit() error {
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	service := domain + "/" + label
	// A loaded service is restarted in place: bootout is asynchronous, and an
	// immediate bootstrap after it fails while launchd is still unloading.
	if exec.Command("launchctl", "print", service).Run() == nil {
		if out, err := exec.Command("launchctl", "kickstart", "-k", service).CombinedOutput(); err != nil {
			return fmt.Errorf("launchctl kickstart: %v: %s", err, strings.TrimSpace(string(out)))
		}
	} else if out, err := exec.Command("launchctl", "bootstrap", domain, unitPath()).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
