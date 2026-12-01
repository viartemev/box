package machinepolicy

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const unitName = "box-machine-policy.service"

// ServiceName is how the user finds the proxy in the service manager.
const ServiceName = "systemd --user " + unitName

func unitPath() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "systemd", "user", unitName)
}

// unitFile renders the systemd user unit that keeps the proxy running, the
// LaunchAgent of macOS.
func unitFile(bin, log string) (string, error) {
	for _, p := range []string{bin, log} {
		if strings.ContainsAny(p, "\n\r") {
			return "", fmt.Errorf("путь %q с переводом строки не годится для unit-файла systemd", p)
		}
	}
	return fmt.Sprintf(`# Сгенерировано box (box machine up) — не править руками.
[Unit]
Description=box: прокси правил сервисов для машин

[Service]
ExecStart=%s __machine-policy-proxy
Restart=always
RestartSec=1
StandardOutput=append:%s
StandardError=append:%s

[Install]
WantedBy=default.target
`, execArg(bin), specifierSafe(log), specifierSafe(log)), nil
}

// specifierSafe keeps systemd from expanding % specifiers (%h, %u) in a path.
func specifierSafe(s string) string { return strings.ReplaceAll(s, "%", "%%") }

// execArg quotes one ExecStart argument: systemd splits the line on spaces,
// expands $VARS and % specifiers, and unescapes \ and " inside quotes.
func execArg(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", "$$")
	return `"` + r.Replace(specifierSafe(s)) + `"`
}

// systemctl runs `systemctl --user`.
func systemctl(args ...string) error {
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

// startUnit enables the unit and (re)starts it.
func startUnit() error {
	for _, args := range [][]string{{"daemon-reload"}, {"enable", unitName}, {"restart", unitName}} {
		if err := systemctl(args...); err != nil {
			if strings.Contains(err.Error(), "bus") {
				return fmt.Errorf("%w\n    нет пользовательского systemd: войдите в систему обычным образом (ssh, консоль); чтобы машины работали и без входа — loginctl enable-linger", err)
			}
			return err
		}
	}
	return nil
}
