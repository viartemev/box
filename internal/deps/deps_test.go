package deps

import (
	"regexp"
	"testing"
)

// install.sh reads the same file with `.`: a line a shell would not take as a
// plain assignment, or a missing pin, fails here and not on someone's machine.
func TestLockIsComplete(t *testing.T) {
	sha := regexp.MustCompile(`^[0-9a-f]{64}$`)
	version := regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)
	for _, k := range []string{"MSB_VERSION", "COREDNS_VERSION"} {
		if !version.MatchString(Get(k)) {
			t.Errorf("%s = %q", k, Get(k))
		}
	}
	for _, p := range []string{"darwin_arm64", "linux_amd64", "linux_arm64"} {
		for _, k := range []string{"MSB_TARBALL_SHA256", "MSB_BIN_SHA256", "MSB_LIBKRUNFW_SHA256", "COREDNS_SHA256"} {
			if !sha.MatchString(pins[k+"_"+p]) {
				t.Errorf("%s_%s = %q", k, p, pins[k+"_"+p])
			}
		}
		if !regexp.MustCompile(`^libkrunfw[A-Za-z0-9.]+$`).MatchString(pins["MSB_LIBKRUNFW_"+p]) {
			t.Errorf("MSB_LIBKRUNFW_%s = %q", p, pins["MSB_LIBKRUNFW_"+p])
		}
	}
	for k, v := range pins {
		if !regexp.MustCompile(`^[A-Z0-9_a-z]+$`).MatchString(k) || !regexp.MustCompile(`^[A-Za-z0-9.]+$`).MatchString(v) {
			t.Errorf("строка не для shell: %s=%s", k, v)
		}
	}
}
