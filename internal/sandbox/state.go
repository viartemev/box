package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// StatePrefix starts the names of the msb volumes that hold agents' session
// history: box-state-<agent>-<hash of the project path>.
const StatePrefix = "box-state-"

// DockerPrefix starts the names of the msb volumes that hold a project's
// /var/lib/docker for --docker: box-docker-<hash of the project path>.
const DockerPrefix = "box-docker-"

// The state volume in the VM; the image hook box-state links the agent's state
// paths (agents.<name>.state) into it.
const (
	GuestState = "/var/lib/box-state"
	stateSize  = "4G" // sparse: takes only what is written
)

// StateVolume names the state volume of an agent in a project. There is one
// per project, not one shared: what a session picked up in its history (a
// prompt injection included) comes back only in the same project.
func StateVolume(agent, workdir string) (string, error) {
	suffix, err := StateSuffix(workdir)
	if err != nil {
		return "", err
	}
	return StatePrefix + agent + suffix, nil
}

// StateSuffix ends the names of all state volumes of a project: "-<hash>".
func StateSuffix(workdir string) (string, error) {
	abs, err := resolveWorkdir(workdir)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(abs))
	return "-" + hex.EncodeToString(sum[:])[:12], nil
}

// DockerVolume names the Docker volume of a project. One per project, like
// the history: an image the agent built or retagged in one session runs in the
// next one only in the same project.
func DockerVolume(workdir string) (string, error) {
	suffix, err := StateSuffix(workdir)
	if err != nil {
		return "", err
	}
	return DockerPrefix + suffix[1:], nil
}

// AcquireState locks the state volume of the agent in the project until
// release is called. It returns "" when another session of the same agent in
// the same project holds it: msb attaches a disk volume to one VM at a time.
func AcquireState(stateDir, agent, workdir string) (name string, release func(), err error) {
	name, err = StateVolume(agent, workdir)
	if err != nil {
		return "", func() {}, err
	}
	return acquireProject(stateDir, name, workdir)
}

// AcquireDocker locks the project's Docker volume, as AcquireState does.
func AcquireDocker(stateDir, workdir string) (name string, release func(), err error) {
	name, err = DockerVolume(workdir)
	if err != nil {
		return "", func() {}, err
	}
	return acquireProject(stateDir, name, workdir)
}

func acquireProject(stateDir, name, workdir string) (string, func(), error) {
	release := func() {}
	f, err := lockVolume(stateDir, name)
	if err != nil || f == nil {
		return "", release, err
	}
	// The hash cannot be turned back into a path: the lock file keeps it for box state ls.
	abs, _ := resolveWorkdir(workdir)
	if err := f.Truncate(0); err == nil {
		_, _ = f.WriteAt([]byte(abs+"\n"), 0)
	}
	return name, func() { f.Close() }, nil
}

// StateInfo is one state volume as box state ls shows it.
type StateInfo struct {
	Name    string
	Agent   string // "" for a Docker volume
	Docker  bool
	Project string // "" when box has no record of the path
	Used    int64  // bytes
}

// StateVolumes lists the state and Docker volumes that msb has.
func StateVolumes(stateDir string) ([]StateInfo, error) {
	msb, err := Msb()
	if err != nil {
		return nil, err
	}
	out, err := exec.Command(msb, "volume", "ls", "--format", "json").Output()
	if err != nil {
		return nil, fmt.Errorf("msb volume ls: %w", err)
	}
	return stateInfos(out, stateDir)
}

func stateInfos(msbJSON []byte, stateDir string) ([]StateInfo, error) {
	var vols []struct {
		Name string `json:"name"`
		Used int64  `json:"used_bytes"`
	}
	if err := json.Unmarshal(msbJSON, &vols); err != nil {
		return nil, fmt.Errorf("msb volume ls: %w", err)
	}
	var out []StateInfo
	for _, v := range vols {
		info := StateInfo{Name: v.Name, Used: v.Used}
		if rest, ok := strings.CutPrefix(v.Name, StatePrefix); ok {
			if i := strings.LastIndex(rest, "-"); i > 0 {
				info.Agent = rest[:i]
			}
		} else if strings.HasPrefix(v.Name, DockerPrefix) {
			info.Docker = true
		} else {
			continue
		}
		if data, err := os.ReadFile(filepath.Join(stateDir, v.Name+".lock")); err == nil {
			info.Project = strings.TrimSpace(string(data))
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// RemoveState deletes a state or Docker volume. The lock keeps a session from
// attaching it meanwhile; one already running holds the lock, and the volume stays.
func RemoveState(stateDir, name string) error {
	if !strings.HasPrefix(name, StatePrefix) && !strings.HasPrefix(name, DockerPrefix) {
		return fmt.Errorf("%s — не том истории агента и не том Docker", name)
	}
	f, err := lockVolume(stateDir, name)
	if err != nil {
		return err
	}
	if f == nil {
		return fmt.Errorf("%s подключён к идущей сессии", name)
	}
	defer f.Close()
	msb, err := Msb()
	if err != nil {
		return err
	}
	if out, err := exec.Command(msb, "volume", "rm", "-q", name).CombinedOutput(); err != nil {
		return fmt.Errorf("msb volume rm %s: %s", name, strings.TrimSpace(string(out)))
	}
	if err := os.Remove(filepath.Join(stateDir, name+".lock")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// CheckVolumeSize says whether msb will attach an existing disk volume with
// this size (resources.docker_disk): it refuses to start a VM that asks for
// another capacity. A volume msb does not have yet fits; so does any, when msb
// cannot be asked — msb run then says what is wrong itself.
func CheckVolumeSize(name, size string) error {
	msb, err := Msb()
	if err != nil {
		return nil
	}
	out, err := exec.Command(msb, "volume", "ls", "--format", "json").Output()
	if err != nil {
		return nil
	}
	return volumeSize(out, name, size)
}

func volumeSize(msbJSON []byte, name, size string) error {
	var vols []struct {
		Name     string `json:"name"`
		Capacity int64  `json:"capacity_bytes"`
	}
	if err := json.Unmarshal(msbJSON, &vols); err != nil {
		return nil
	}
	want := sizeBytes(size)
	for _, v := range vols {
		if v.Name == name && want > 0 && v.Capacity != want {
			return fmt.Errorf("том %s размером %s, а запрошен %s", name, sizeString(v.Capacity), size)
		}
	}
	return nil
}

// sizeBytes reads a size of box's config (4G, 512M) the way msb does: binary units.
func sizeBytes(v string) int64 {
	if v == "" {
		return 0
	}
	n, err := strconv.ParseInt(v[:len(v)-1], 10, 64)
	if err != nil {
		return 0
	}
	switch v[len(v)-1] {
	case 'K':
		return n << 10
	case 'M':
		return n << 20
	case 'G':
		return n << 30
	case 'T':
		return n << 40
	}
	return 0
}

func sizeString(n int64) string {
	for _, u := range []struct {
		shift  uint
		suffix string
	}{{40, "T"}, {30, "G"}, {20, "M"}, {10, "K"}} {
		if n > 0 && n%(1<<u.shift) == 0 {
			return fmt.Sprintf("%d%s", n>>u.shift, u.suffix)
		}
	}
	return fmt.Sprintf("%d байт", n)
}

// stateArgs attaches the state volume and tells the hook which paths to link.
func stateArgs(volume string, paths []string) []string {
	return []string{
		"--mount-named", fmt.Sprintf("%s:%s:kind=disk,size=%s", volume, GuestState, stateSize),
		"-e", "BOX_STATE_DIR=" + GuestState,
		"-e", "BOX_STATE=" + strings.Join(paths, ":"),
	}
}
