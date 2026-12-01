// Package deps holds the pins of the external binaries box runs: microsandbox
// and CoreDNS. deps.lock is the one place they are written down: install.sh
// sources it, box embeds it, scripts/bump-deps.sh writes it.
package deps

import (
	_ "embed"
	"runtime"
	"strings"
)

//go:embed deps.lock
var lock string

var pins = parse(lock)

func parse(data string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(data, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(k, "#") {
			m[k] = v
		}
	}
	return m
}

// Get returns a pin that is the same on every platform (MSB_VERSION).
func Get(key string) string { return pins[key] }

// Platform is how the lock names a platform: darwin_arm64, linux_amd64.
func Platform() string { return runtime.GOOS + "_" + runtime.GOARCH }

// For returns a pin of this platform (MSB_BIN_SHA256), "" if box does not
// support the platform.
func For(key string) string { return pins[key+"_"+Platform()] }
