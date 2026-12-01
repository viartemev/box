package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"box/internal/config"
)

// workdirMounts mounts the working copy and returns the guest working directory.
func workdirMounts(dir, mount string, samePath bool, snap *Snapshot) ([]string, string, error) {
	abs, err := hostWorkdir(dir)
	if err != nil {
		return nil, "", err
	}
	guest := GuestWork
	if samePath {
		guest = abs
	}
	mounts, err := folderMounts(abs, guest, mount, snap)
	return mounts, guest, err
}

// hostFolder resolves a folder for mounting and refuses one that would hand
// the agent the host (checkWorkdir).
func hostFolder(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	// msb refuses paths through symlinks such as /var → /private/var.
	if abs, err = filepath.EvalSymlinks(abs); err != nil {
		return "", err
	}
	return abs, checkFolder(abs)
}

// folderMounts mounts a resolved host folder at guest: read-only, or writable
// with every .git in it read-only.
func folderMounts(abs, guest, mount string, snap *Snapshot) ([]string, error) {
	samePath := guest == abs
	owner := fmt.Sprintf("uid=%d,gid=%d", agentUID, agentUID)
	if mount == "ro" {
		return volume(abs, guest, "ro,"+owner)
	}
	var out []string
	add := func(host, guest, opts string) error {
		v, err := volume(host, guest, opts)
		out = append(out, v...)
		return err
	}
	if err := add(abs, guest, owner); err != nil {
		return nil, err
	}
	// A writable .git lets the agent run code on the host: core.fsmonitor in
	// .git/config is executed by the next `git status` there (checked in the spike).
	gitPath := filepath.Join(abs, ".git")
	fi, err := os.Stat(gitPath)
	switch {
	case err != nil:
	case fi.IsDir():
		if err := add(gitPath, guest+"/.git", "ro,"+owner); err != nil {
			return nil, err
		}
	default:
		// A worktree or submodule: .git is a file. Left writable, it could be
		// replaced with a directory. A read-only file mount cannot be written,
		// removed or renamed from the VM (checked with msb 0.7.14).
		if err := add(gitPath, guest+"/.git", "ro"); err != nil {
			return nil, err
		}
		if samePath {
			// A git worktree (bb creates one per thread): .git points at
			// <repo>/.git/worktrees/<name> by absolute path, so the main .git must be
			// visible at the same path — read-only.
			common, err := worktreeCommonDir(gitPath)
			if err != nil {
				return nil, err
			}
			if common != "" {
				if err := add(common, common, "ro,"+owner); err != nil {
					return nil, err
				}
			}
		}
	}
	// Repositories below the root (submodules, nested checkouts) are protected the
	// same way. The agent can still rename their parent directory and build a new
	// .git in its place; the report after the session shows that (Snapshot.Report).
	var nested []string
	if snap != nil && snap.root == abs {
		nested = snap.nestedGit
	} else if nested, err = nestedGit(abs); err != nil {
		return nil, err
	}
	// The ones past the limit would stay writable, and the report after the
	// session does not look inside a .git: no session then.
	if len(nested) > maxNestedGit {
		return nil, fmt.Errorf("в папке %s вложенных .git %d, а только на чтение box монтирует не больше %d: остальные агент мог бы менять, и git на хосте выполнил бы команды из их config. Запустите box в папке поуже", abs, len(nested), maxNestedGit)
	}
	for _, rel := range nested {
		opts := "ro"
		if isDir(filepath.Join(abs, rel)) {
			opts += "," + owner
		}
		// A .git that cannot be mounted read-only would stay writable: no session then.
		if err := add(filepath.Join(abs, rel), filepath.Join(guest, rel), opts); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// volume is one msb -v flag; every host folder box mounts goes through it.
// msb splits host:guest:options at ":" and the options at ",", so a path with
// either would mount another folder, or at another place, than meant.
func volume(host, guest, opts string) ([]string, error) {
	for _, p := range []string{host, guest} {
		if strings.ContainsAny(p, ":,\n\r") {
			return nil, fmt.Errorf("путь %q: в нём «:», «,» или перевод строки — msb не смонтирует его как есть, переименуйте папку", p)
		}
	}
	spec := host + ":" + guest
	if opts != "" {
		spec += ":" + opts
	}
	return []string{"-v", spec}, nil
}

// hostWorkdir resolves the working copy to the absolute path msb mounts and
// refuses directories that would hand the agent the host (checkWorkdir).
func hostWorkdir(dir string) (string, error) {
	if dir == "" {
		return "", errors.New("не указана рабочая папка")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	// msb refuses paths through symlinks such as /var → /private/var.
	if abs, err = filepath.EvalSymlinks(abs); err != nil {
		return "", err
	}
	return abs, checkFolder(abs)
}

// resolveWorkdir returns the working copy's absolute path without symlinks:
// the path that is mounted, and the one the state volume is named after.
func resolveWorkdir(dir string) (string, error) {
	if dir == "" {
		return "", errors.New("не указана рабочая папка")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	// msb refuses paths through symlinks such as /var → /private/var.
	return filepath.EvalSymlinks(abs)
}

// Every mount is a separate share in the VM, so their number is limited. A
// folder with more nested .git than this is refused as a writable mount.
const maxNestedGit = 32

// NestedGit lists .git entries (directories, files, symlinks) below the root,
// as paths relative to it. The root's own .git is handled by the caller.
// A folder of the user's it cannot list is an error: a .git could hide in it.
func NestedGit(root string) ([]string, error) {
	return nestedGit(root)
}

// nestedGit is NestedGit that refuses, like TakeSnapshot, a folder of the
// user's it cannot list: a .git in it would stay writable.
func nestedGit(root string) ([]string, error) {
	var out []string
	var closed error
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if path == root {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if err != nil {
			if info, ierr := d.Info(); closed == nil && (ierr != nil || ownedByUser(info)) {
				closed = unreadableErr(root, rel, err)
			}
			return nil
		}
		if d.Name() != ".git" {
			return nil
		}
		if rel != ".git" {
			out = append(out, rel)
		}
		if d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	if err == nil {
		err = closed
	}
	return out, err
}

// hostDirs must not be the workdir, lie above it or below it. Paths are
// relative to the home directory unless absolute. The workdir is mounted
// writable in box mode and readable in ask mode, so each entry is a place where
// the agent would either plant code that the host runs later or read
// credentials that the proxy is meant to keep out of the VM.
var hostDirs = []string{
	// box itself: with ~/.config/box writable the agent adds a service with
	// someone else's secret on its own host and gets the real token in the next
	// session. ~/.config also holds glab/gh/gcloud tokens and fish, git and
	// nvim configs that the host executes.
	".config", ".box", ".microsandbox", "Library",
	// Executables on the host PATH (~/.local/bin links to box and msb) and
	// shell code sourced by every new terminal.
	".local", "bin", "go/bin", ".oh-my-zsh",
	// Coding agents and editors on the host: settings, hooks and extensions run
	// there without asking.
	".claude", ".codex", ".pi", ".vscode", ".cursor",
	// Keys and cloud credentials.
	".ssh", ".gnupg", ".password-store", ".aws", ".azure", ".oci", ".kube", ".minikube", ".terraform.d",
	// Container runtimes: registry credentials, the Docker socket and the
	// configs of the VMs that run containers with host mounts.
	".docker", ".colima", ".lima", ".orbstack",
	// Package managers: registry tokens (settings.xml, gradle.properties,
	// credentials.toml, ~/.gem/credentials) and binaries on PATH (~/.cargo/bin).
	".m2", ".gradle", ".cargo", ".npm", ".gem", ".nuget",
	// Version managers and runtimes: their shims and binaries are on the host
	// PATH (node, python, ruby, java, rustc), and shell profiles source their
	// init scripts (nvm.sh, sdkman-init.sh).
	".nvm", ".pyenv", ".rbenv", ".asdf", ".bun", ".volta", ".rustup", ".sdkman", ".deno",
	// Homebrew prefixes: their bin is on PATH and /opt/homebrew is owned by the
	// user, so a git or ssh replaced there runs on the host.
	"/opt/homebrew", "/usr/local",
}

// checkFolder is checkWorkdir for a folder the user names (the working folder,
// --mount). It also refuses a folder that is .git or
// lies inside one: mounted writable it gives the agent the config and hooks
// git runs on the host, which the read-only mount of <folder>/.git does not
// cover. Any case: APFS takes .GIT for .git.
func checkFolder(abs string) error {
	for _, part := range strings.Split(abs, string(filepath.Separator)) {
		if strings.EqualFold(part, ".git") {
			return fmt.Errorf("папка %s — это .git или лежит внутри него: агент менял бы config и хуки, которые git выполняет на хосте. Запустите box в папке проекта", abs)
		}
	}
	return checkWorkdir(abs)
}

// checkWorkdir refuses directories whose mount would hand the agent the host
// itself: the home directory (ssh keys, shell profiles), box's own files and
// hostDirs.
func checkWorkdir(abs string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		// Without it ~/.ssh and the rest have no place to compare against.
		return fmt.Errorf("не задана домашняя папка (%v): без неё box не проверит, что папка %s не открывает агенту хост", err, abs)
	}
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	// APFS is case-insensitive by default and EvalSymlinks keeps the case it
	// was given: ~/.SSH is ~/.ssh. Nor does it see firmlinks:
	// /System/Volumes/Data/Users/me is ~ under another path. So paths are
	// compared as strings and, where they exist, as files.
	within := func(dir, parent string) bool {
		d, p := strings.ToLower(dir), strings.ToLower(parent)
		if d == p || strings.HasPrefix(d, strings.TrimSuffix(p, "/")+"/") {
			return true
		}
		pi, err := os.Stat(parent)
		return err == nil && sameOrBelow(dir, pi)
	}
	if within(home, abs) {
		return fmt.Errorf("папка %s — домашняя или выше неё: в VM попали бы ключи ssh, профили шелла и конфиг box. Запустите box в папке проекта", abs)
	}
	// config.Dir() is under ~/.config today; it is checked on its own in case
	// it moves, and MSB_HOME may point elsewhere. Only the first match is reported.
	for _, p := range append(append(slices.Clone(hostDirs), platformHostDirs(runtime.GOOS)...), config.Dir(), MsbHome()) {
		if !filepath.IsAbs(p) {
			p = filepath.Join(home, p)
		}
		if real, err := filepath.EvalSymlinks(p); err == nil {
			p = real
		}
		if within(p, abs) || within(abs, p) {
			return fmt.Errorf("папка %s пересекается с %s: оттуда агент добрался бы до хоста. Запустите box в папке проекта", abs, p)
		}
	}
	return nil
}

// sameOrBelow reports whether dir or one of its ancestors is the folder parent.
func sameOrBelow(dir string, parent fs.FileInfo) bool {
	for {
		if fi, err := os.Stat(dir); err == nil && os.SameFile(fi, parent) {
			return true
		}
		up := filepath.Dir(dir)
		if up == dir {
			return false
		}
		dir = up
	}
}

// platformHostDirs are the directories the OS keeps the user's secrets and the
// services it starts in: the keyrings and systemd user units on Linux,
// ~/Library with its keychains and LaunchAgents on macOS. hostDirs has the rest.
func platformHostDirs(goos string) []string {
	if goos == "linux" {
		return []string{filepath.Join(".local", "share", "keyrings"), filepath.Join(".config", "systemd")}
	}
	return []string{"Library"}
}

// within reports whether dir is parent or lies below it.
func within(dir, parent string) bool {
	return dir == parent || strings.HasPrefix(dir, strings.TrimSuffix(parent, "/")+"/")
}

// worktreeCommonDir returns the main repository's .git for a worktree's .git
// file, "" when the file is not a worktree's (a submodule's gitdir is relative)
// or its repository is gone. The file lies in a folder the agent writes to,
// and a .git file in a cloned project is anyone's: its target is mounted only
// when it is a <repo>/.git that passes the working folder rules and whose
// worktrees/<name>/gitdir points back at this very file, as git worktree add
// leaves them. Anything else is refused: "gitdir: ~/.ssh/worktrees/x" would
// mount ~/.ssh.
func worktreeCommonDir(gitFile string) (string, error) {
	data, err := os.ReadFile(gitFile)
	if err != nil {
		return "", nil
	}
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	if !ok || !filepath.IsAbs(gitdir) {
		return "", nil
	}
	// <repo>/.git/worktrees/<name> → <repo>/.git
	if filepath.Base(filepath.Dir(gitdir)) != "worktrees" {
		return "", nil
	}
	if _, err := os.Stat(gitdir); err != nil {
		return "", nil // a stale worktree: nothing to mount, git in the VM just fails
	}
	common, err := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(gitdir)))
	if err != nil {
		return "", nil
	}
	refuse := fmt.Sprintf("%s ссылается на %s", gitFile, gitdir)
	if filepath.Base(common) != ".git" {
		return "", fmt.Errorf("%s: это не <репозиторий>/.git/worktrees/<имя> (%s), такую папку box не смонтирует", refuse, common)
	}
	if err := checkWorkdir(common); err != nil {
		return "", fmt.Errorf("%s: %w", refuse, err)
	}
	back, err := os.ReadFile(filepath.Join(gitdir, "gitdir"))
	if err != nil {
		return "", fmt.Errorf("%s, но в нём нет файла gitdir: это не worktree этой папки, box его не смонтирует", refuse)
	}
	backPath := strings.TrimSpace(string(back))
	if !filepath.IsAbs(backPath) {
		backPath = filepath.Join(gitdir, backPath) // worktree.useRelativePaths
	}
	a, errA := os.Stat(backPath)
	b, errB := os.Stat(gitFile)
	if errA != nil || errB != nil || !os.SameFile(a, b) {
		return "", fmt.Errorf("%s, но тот worktree принадлежит %s: box его не смонтирует", refuse, backPath)
	}
	return common, nil
}
