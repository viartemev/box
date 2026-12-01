package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"box/internal/config"
	"box/internal/sandbox"
)

const stateUsage = `box state — что проект хранит между сессиями: история агентов (тома msb
box-state-<агент>-<хэш папки>) и образы Docker при --docker (box-docker-<хэш папки>)

  box state ls              тома: что, папка проекта, сколько занято
  box clean state <папка>      удалить историю всех агентов и образы Docker этого проекта (или имя тома из ls)
  box clean state --all        удалить все тома

Сессия с чистого листа, тома не трогаются: box --fresh. Том занят, пока идёт сессия в этом проекте.
`

// historyVolume gives a session with a working directory the agent's history
// volume for this project. The returned function frees it; call it after the
// sandbox is gone. task and bb always start clean.
func historyVolume(cfg *config.Config, s *sandbox.Session, fresh bool) (release func()) {
	none := func() {}
	// A question in the background must not take the history from the session
	// in the terminal: the volume goes to one session at a time.
	if fresh || s.Detach || len(cfg.Agents[s.Agent].State) == 0 {
		return none
	}
	if m := cfg.Modes[s.Mode].Mount; m != "ro" && m != "rw" {
		return none
	}
	name, release, err := sandbox.AcquireState(stateDir(), s.Agent, s.Workdir)
	switch {
	case err != nil:
		fmt.Fprintln(os.Stderr, "box: предупреждение: история агента:", err)
	case name == "":
		fmt.Fprintf(os.Stderr, "box: история %s в этой папке занята другой сессией — эта сессия начнётся с чистого листа и ничего не сохранит\n", s.Agent)
	}
	s.State = name
	return release
}

// checkVolumeSize is sandbox.CheckVolumeSize; tests replace it to keep msb out.
var checkVolumeSize = sandbox.CheckVolumeSize

// dockerCache gives a --docker session the project's Docker volume: pulled
// images and build layers stay for the next session in the same folder. The
// returned function frees it; call it after the sandbox is gone.
// task and read-only folders keep the Docker disk inside the VM.
func dockerCache(cfg *config.Config, s *sandbox.Session, fresh bool) (release func()) {
	none := func() {}
	// Only working together keeps the images: a question and untrusted code leave nothing behind.
	if !s.Docker || fresh || cfg.Modes[s.Mode].Mount != "rw" {
		return none
	}
	name, release, err := sandbox.AcquireDocker(stateDir(), s.Workdir)
	switch {
	case err != nil:
		fmt.Fprintln(os.Stderr, "box: предупреждение: образы Docker проекта:", err)
	case name == "":
		fmt.Fprintln(os.Stderr, "box: образы Docker этой папки заняты другой сессией — эта скачает их заново и ничего не сохранит")
	default:
		// msb would refuse to start the VM: resources.docker_disk changed since the volume was made.
		if err := checkVolumeSize(name, cfg.Resources.DockerDisk); err != nil {
			fmt.Fprintf(os.Stderr, "box: %v (resources.docker_disk) — эта сессия скачает образы заново и ничего не сохранит. Пересоздать том: box clean state %s\n", err, name)
			release()
			return none
		}
	}
	s.DockerCache = name
	return release
}

var stateCommands = []command{
	{name: "ls", run: noArgs(stateList)},
	{name: "list", run: noArgs(stateList)},
}

func stateList() error {
	vols, err := sandbox.StateVolumes(stateDir())
	if err != nil {
		return err
	}
	if len(vols) == 0 {
		fmt.Println("сохранённой истории агентов и образов Docker нет")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ТОМ\tЧТО\tПАПКА\tЗАНЯТО")
	for _, v := range vols {
		project := v.Project
		if project == "" {
			project = "?"
		}
		what := "история " + v.Agent
		if v.Docker {
			what = "образы Docker"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", v.Name, what, project, humanBytes(v.Used))
	}
	return tw.Flush()
}

// stateRemove deletes the history of every agent in a project, or all of it.
// A volume in use by a running session is skipped and reported.
func stateRemove(target string) error {
	vols, err := sandbox.StateVolumes(stateDir())
	if err != nil {
		return err
	}
	var names []string
	for _, v := range vols {
		if stateMatches(v, target) {
			names = append(names, v.Name)
		}
	}
	if len(names) == 0 {
		fmt.Println("удалять нечего: томов нет")
		return nil
	}
	var failed []string
	for _, name := range names {
		if err := sandbox.RemoveState(stateDir(), name); err != nil {
			fmt.Fprintln(os.Stderr, "box:", err)
			failed = append(failed, name)
			continue
		}
		fmt.Println("удалён", name)
	}
	if len(failed) > 0 {
		return fmt.Errorf("не удалены: %s", strings.Join(failed, ", "))
	}
	return nil
}

// stateMatches reports whether box clean state <target> removes the volume:
// --all, the volume's name from box state ls, or the project folder. A folder
// that is gone is matched by the path box recorded for the volume.
func stateMatches(v sandbox.StateInfo, target string) bool {
	if target == "--all" || target == v.Name {
		return true
	}
	if suffix, err := sandbox.StateSuffix(target); err == nil {
		return strings.HasSuffix(v.Name, suffix)
	}
	abs, err := filepath.Abs(target)
	return err == nil && v.Project != "" && abs == v.Project
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f ГБ", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f МБ", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%d КБ", n>>10)
	}
}
