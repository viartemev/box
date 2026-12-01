package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"box/internal/config"
)

// Mount is an extra host folder in the VM (--mount, project profiles).
type Mount struct {
	Host  string // absolute host path
	Guest string // path in the VM
	RW    bool
}

// Extra folders go below these: elsewhere they could cover the system, the
// tools or the working copy.
var guestRoots = []string{"/mnt", "/home/agent"}

// ParseMount reads <host>[:<guest>][:ro|:rw]. The default is read-only at
// /mnt/<folder name>: writing must be asked for.
func ParseMount(spec string) (Mount, error) {
	parts := strings.Split(spec, ":")
	m := Mount{}
	if n := len(parts); n > 1 && (parts[n-1] == "ro" || parts[n-1] == "rw") {
		m.RW = parts[n-1] == "rw"
		parts = parts[:n-1]
	}
	if len(parts) > 2 || parts[0] == "" {
		return Mount{}, fmt.Errorf("%q: нужно <папка>[:<путь в VM>][:ro|:rw]", spec)
	}
	abs, err := filepath.Abs(config.ExpandHome(parts[0]))
	if err != nil {
		return Mount{}, err
	}
	m.Host = abs
	m.Guest = filepath.Join("/mnt", filepath.Base(abs))
	if len(parts) == 2 {
		m.Guest = strings.TrimSuffix(parts[1], "/")
	}
	if strings.Contains(m.Host, ",") {
		return Mount{}, fmt.Errorf("%q: запятая в пути не поддерживается", spec)
	}
	if err := checkGuest(m.Guest); err != nil {
		return Mount{}, fmt.Errorf("%q: %w", spec, err)
	}
	return m, nil
}

// checkGuest keeps an extra folder below /mnt or /home/agent, off the agent's
// own dot-directories: its config and box's hooks (~/.box) live there.
func checkGuest(g string) error {
	if !filepath.IsAbs(g) || filepath.Clean(g) != g || strings.Contains(g, ",") {
		return fmt.Errorf("путь в VM %q — абсолютный, без .. и запятых", g)
	}
	for _, root := range guestRoots {
		rel, ok := strings.CutPrefix(g, root+"/")
		if !ok {
			continue
		}
		if root == "/home/agent" && strings.HasPrefix(rel, ".") {
			return fmt.Errorf("путь в VM %s: скрытые папки в /home/agent — настройки агента и box", g)
		}
		return nil
	}
	return fmt.Errorf("путь в VM %s: только внутри /mnt или /home/agent", g)
}

// checkMounts validates the extra folders without reading them: what
// extraMounts refuses, minus the walk for nested .git. It returns the resolved
// host folders. work is the guest working directory, "" if there is none.
func checkMounts(mounts []Mount, modeMount, work string) ([]string, error) {
	if len(mounts) == 0 {
		return nil, nil
	}
	if modeMount == "none" {
		return nil, errors.New("в этом режиме с хоста ничего не монтируется: проект клонируется в VM")
	}
	var abss, taken []string
	if work != "" {
		taken = append(taken, work)
	}
	for _, m := range mounts {
		if m.RW && modeMount != "rw" {
			return nil, fmt.Errorf("папка %s на запись: в этом режиме всё только на чтение", m.Host)
		}
		if err := checkGuest(m.Guest); err != nil {
			return nil, err
		}
		for _, t := range taken {
			if within(m.Guest, t) || within(t, m.Guest) {
				return nil, fmt.Errorf("папка %s: путь в VM %s занят или пересекается с %s — укажите свой: --mount <папка>:<путь в VM>", m.Host, m.Guest, t)
			}
		}
		taken = append(taken, m.Guest)
		if fi, err := os.Stat(m.Host); err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("дополнительная папка %s не найдена", m.Host)
		}
		abs, err := hostFolder(m.Host)
		if err != nil {
			return nil, err
		}
		abss = append(abss, abs)
	}
	return abss, nil
}

// extraMounts mounts the session's extra folders. They get the checks of the
// working copy (checkWorkdir); a writable one also its read-only .git. work is
// the guest working directory, "" if there is none.
func extraMounts(mounts []Mount, modeMount, work string) ([]string, error) {
	abss, err := checkMounts(mounts, modeMount, work)
	if err != nil {
		return nil, err
	}
	var args []string
	for i, m := range mounts {
		mode := "ro"
		if m.RW {
			mode = "rw"
		}
		v, err := folderMounts(abss[i], m.Guest, mode, nil)
		if err != nil {
			return nil, err
		}
		args = append(args, v...)
	}
	return args, nil
}
