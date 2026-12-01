package dns

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const unitName = "box-dns.service"

// ServiceName is how the user finds the resolver in the service manager.
const ServiceName = "systemd --user " + unitName

func unitPath() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "systemd", "user", unitName)
}

// unitFile renders the systemd user unit that keeps CoreDNS running. It is the
// LaunchAgent of macOS: restarted whenever it exits, output appended to the log.
func unitFile(bin, corefile, log string) (string, error) {
	for _, p := range []string{bin, corefile, log} {
		if strings.ContainsAny(p, "\n\r") {
			return "", fmt.Errorf("путь %q с переводом строки не годится для unit-файла systemd", p)
		}
	}
	return fmt.Sprintf(`# Сгенерировано box (box setup) — не править руками.
[Unit]
Description=box: DNS-резолвер для песочниц (CoreDNS)

[Service]
ExecStart=%s -conf %s
Restart=always
RestartSec=1
StandardOutput=append:%s
StandardError=append:%s

[Install]
WantedBy=default.target
`, execArg(bin), execArg(corefile), specifierSafe(log), specifierSafe(log)), nil
}

// specifierSafe keeps systemd from expanding % specifiers (%h, %u) in a path.
func specifierSafe(s string) string { return strings.ReplaceAll(s, "%", "%%") }

// execArg quotes one ExecStart argument: systemd splits the line on spaces,
// expands $VARS and % specifiers, and unescapes \ and " inside quotes.
func execArg(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", "$$")
	return `"` + r.Replace(specifierSafe(s)) + `"`
}

// systemctl runs `systemctl --user`; tests replace it.
var systemctl = func(args ...string) error {
	out, err := exec.Command("systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(string(out))
	if msg == "" {
		msg = err.Error()
	}
	return fmt.Errorf("systemctl --user %s: %s", strings.Join(args, " "), msg)
}

// startUnit enables the unit and (re)starts it. restart also starts a stopped
// unit, and, like kickstart -k on macOS, makes systemd reopen the log after it
// was rotated.
func startUnit() error {
	for _, args := range [][]string{{"daemon-reload"}, {"enable", unitName}, {"restart", unitName}} {
		if err := systemctl(args...); err != nil {
			// No user manager: a shell from su or sudo, a container, a session
			// that has already ended.
			if strings.Contains(err.Error(), "bus") {
				return fmt.Errorf("%w\n    нет пользовательского systemd: войдите в систему обычным образом (ssh, консоль); чтобы резолвер работал и без входа — loginctl enable-linger", err)
			}
			return err
		}
	}
	return nil
}
