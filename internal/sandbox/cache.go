package sandbox

import "fmt"

// GoCachePrefix starts the names of the msb volumes that hold the Go build cache.
const GoCachePrefix = "box-go-cache-"

// ToolchainCachePrefix starts the names of a toolchain's cache volumes
// (toolchains.<name>.cache). The config keeps the name "go" for Go itself.
func ToolchainCachePrefix(toolchain string) string { return "box-" + toolchain + "-cache-" }

// AcquireGoCache picks a free Go cache volume out of n (see AcquireCache).
func AcquireGoCache(stateDir string, n int) (name string, release func(), err error) {
	return AcquireCache(stateDir, GoCachePrefix, n)
}

// AcquireCache picks a free cache volume <prefix><1..n> and holds a lock on it
// until release is called. msb attaches a disk volume to one VM at a time and
// refuses a second one, so every running session needs its own; a shared host
// folder instead would race (two VMs downloading one module broke the build).
// It returns "" when all n are taken: the session then builds without a cache.
func AcquireCache(stateDir, prefix string, n int) (name string, release func(), err error) {
	release = func() {}
	for i := 1; i <= n; i++ {
		name := fmt.Sprintf("%s%d", prefix, i)
		f, err := lockVolume(stateDir, name)
		if err != nil {
			return "", release, err
		}
		if f != nil {
			return name, func() { f.Close() }, nil
		}
	}
	return "", release, nil
}
