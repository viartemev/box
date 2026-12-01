package sandbox

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

// Finding is a file the agent changed that the host may later execute, or a
// symlink it created that points outside the working copy.
type Finding struct {
	Path   string
	Reason string
	// Escape marks a symlink pointing outside the working copy: writing through
	// it changes a host file.
	Escape bool
}

// depDirs hold code that the host runs as is: third-party code, yarn's own
// release and plugins, Python bytecode (run instead of the source when its
// header matches). Changes there are reported once per directory: listing
// every file would bury the rest.
var depDirs = map[string]string{
	"node_modules": depReason,
	"vendor":       depReason,
	".venv":        depReason,
	"venv":         depReason,
	".yarn":        "yarn, его плагины и пакеты выполняются на хосте",
	"__pycache__":  "байткод Python: выполнится вместо исходника рядом",
}

const depReason = "код зависимостей выполняется на хосте"

// Files the developer or their tools run on the host. The first match wins, so
// agent settings come before the generic script rule: a hook script under
// .claude/ is reported as what it is. Manifests edited in every ordinary change
// (pyproject.toml, Cargo.toml, go.mod) are left out: they would bury the rest,
// and the code they pull in shows up as dependency changes. npm lock files and
// requirements*.txt are in: they name where a package is fetched from, so one
// edited line installs anyone's code at the next npm ci or pip install.
var hostExecuted = []struct {
	re     *regexp.Regexp
	reason string
}{
	// Agents launched on the host after the session read these from the project.
	{regexp.MustCompile(`(^|/)\.(claude|cursor|codex|gemini|continue|pi|windsurf|roo|kiro|amazonq|opencode|junie|goose|aider[^/]*)/`), "настройки агента: хуки, команды и MCP-серверы сработают у агента на хосте"},
	{regexp.MustCompile(`(^|/)(\.mcp\.json|opencode\.jsonc?|\.aider\.conf\.ya?ml)$`), "MCP-серверы и настройки агента: агент на хосте запустит их команды"},
	{regexp.MustCompile(`(^|/)(CLAUDE(\.local)?\.md|AGENTS\.md|GEMINI\.md|\.cursorrules|\.windsurfrules|\.clinerules|\.github/copilot-instructions\.md)$`), "инструкции агента: агент на хосте прочтёт их в следующей сессии, уже без песочницы"},
	{regexp.MustCompile(`(^|/)(\.?mise(\.[\w-]+)?\.toml|\.tool-versions)$|(^|/)(\.mise|\.config/mise)/|(^|/)mise/config\.toml$`), "mise/asdf: выполнится при входе в папку или вызове инструмента"},
	{regexp.MustCompile(`(^|/)(\.npmrc|\.yarnrc(\.yml)?|\.pnpmfile\.cjs|\.pnp\.c?js|\.pnp\.loader\.mjs)$`), "настройки npm/yarn/pnpm: выполнятся при их запуске"},
	// A lock file names where each package comes from: an install takes it from there.
	{regexp.MustCompile(`(^|/)(package-lock\.json|npm-shrinkwrap\.json|yarn\.lock|pnpm-lock\.yaml|bun\.lockb?)$`), "lock-файл: npm/yarn/pnpm поставят пакеты оттуда, куда он указывает"},
	{regexp.MustCompile(`(^|/)requirements[^/]*\.(txt|in)$`), "зависимости Python: pip поставит то, что там указано, со своими скриптами сборки"},
	{regexp.MustCompile(`(^|/)[^/]+\.pyc$`), "байткод Python: выполнится вместо исходника рядом"},
	// JS tools load their config as code: eslint, prettier, vite, jest, vitest,
	// webpack, babel, next, nuxt, tailwind and the rest.
	{regexp.MustCompile(`(^|/)([^/]+\.config|\.[\w-]+rc)\.[cm]?[jt]s$`), "конфиг JS-инструмента: выполнится при его запуске"},
	{regexp.MustCompile(`(^|/)(gradlew|mvnw|(build|settings)\.gradle(\.kts)?|pom\.xml)$|(^|/)(gradle/wrapper|\.mvn)/`), "сборка: выполнится при gradle/mvn"},
	{regexp.MustCompile(`(^|/)build\.rs$`), "сборка: выполнится при cargo build"},
	{regexp.MustCompile(`(^|/)setup\.py$`), "сборка: выполнится при pip install"},
	{regexp.MustCompile(`(^|/)conftest\.py$`), "pytest: выполнится при любом запуске тестов"},
	{regexp.MustCompile(`(^|/)(noxfile\.py|tox\.ini)$`), "тесты Python: выполнится при nox/tox"},
	{regexp.MustCompile(`(^|/)(Rakefile|Gemfile|[^/]+\.gemspec)$`), "Ruby: выполнится при rake/bundle"},
	{regexp.MustCompile(`(^|/)composer\.json$`), "composer scripts"},
	{regexp.MustCompile(`(^|/)(CMakeLists\.txt|[^/]+\.cmake)$`), "сборка: выполнится при cmake"},
	{regexp.MustCompile(`(^|/)\.devcontainer/`), "devcontainer: initializeCommand выполнится на хосте"},
	{regexp.MustCompile(`(^|/)\.github/workflows/`), "CI: выполнится в GitHub Actions"},
	{regexp.MustCompile(`(^|/)([Mm]akefile(\.[^/]*)?|GNUmakefile|[^/]+\.mk|Taskfile\.ya?ml|justfile|Justfile)$`), "сборка: выполнится при make/task/just"},
	{regexp.MustCompile(`\.(sh|bash|zsh|command)$`), "скрипт"},
	{regexp.MustCompile(`(^|/)\.envrc$`), "direnv"},
	{regexp.MustCompile(`(^|/)\.(vscode|idea|zed|run)/|\.code-workspace$`), "настройки IDE: задачи и запуск"},
	{regexp.MustCompile(`(^|/)package\.json$`), "npm scripts"},
	{regexp.MustCompile(`(^|/)(\.pre-commit-config\.yaml|\.?lefthook(-local)?\.(ya?ml|toml|json)|\.husky/)`), "git-хуки"},
	{regexp.MustCompile(`(^|/)(\.gitlab-ci\.yml|\.gitlab/)`), "CI: выполнится в пайплайне MR"},
	{regexp.MustCompile(`(^|/)(docker-compose[^/]*\.ya?ml|compose[^/]*\.ya?ml|(Dockerfile|Containerfile)[^/]*|[^/]+\.[Dd]ockerfile)$`), "Docker"},
}

var goGenerate = regexp.MustCompile(`(?m)^//go:generate `)

// fileID tells whether a path still holds the same file. ctime and the inode
// are set by the host kernel: unlike mtime, the agent cannot put them back
// (`touch -d` changes mtime only, and itself moves ctime forward).
type fileID struct {
	size  int64
	mode  fs.FileMode
	mtime int64
	ctime int64
	ino   uint64
}

// Snapshot is the state of a working copy before a session.
type Snapshot struct {
	root  string
	files map[string]fileID
	// nestedGit lists the .git entries below the root, in walk order: Build
	// mounts them read-only, so the working copy is walked once before the session.
	nestedGit []string
	// dirs holds the mode of every other directory: a folder made unreadable
	// hides what changed in it, and that must show up.
	dirs map[string]fs.FileMode
	// unreadable are folders of another owner that box cannot list. The agent
	// cannot open them either (msb runs as the user), so they are not refused.
	unreadable map[string]bool
}

// TakeSnapshot records every file under dir. Only metadata is read, so it is
// cheap even with node_modules; .git directories are recorded but not entered.
// A folder of the user's that cannot be listed is an error: a .git in it would
// not be mounted read-only, and the agent can chmod the folder open from the VM.
func TakeSnapshot(dir string) (*Snapshot, error) {
	// The same root as workdirMounts: Build checks it before taking .git from here.
	// A relative root would also make every symlink look like one pointing outside.
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return nil, err
	}
	s := &Snapshot{root: root, files: map[string]fileID{}, dirs: map[string]fs.FileMode{}, unreadable: map[string]bool{}}
	var closed error
	err = walk(root, func(rel string, d fs.DirEntry, id fileID) {
		s.files[rel] = id
		if d.Name() == ".git" && rel != ".git" {
			s.nestedGit = append(s.nestedGit, rel)
		}
	}, func(rel string, info fs.FileInfo, err error) {
		if info != nil {
			s.dirs[rel] = info.Mode()
		}
		if err == nil {
			return
		}
		if info != nil && !ownedByUser(info) {
			s.unreadable[rel] = true
		} else if closed == nil {
			closed = unreadableErr(root, rel, err)
		}
	})
	if err == nil {
		err = closed
	}
	return s, err
}

// unreadableErr refuses a session over a folder of the user's that cannot be listed.
func unreadableErr(root, rel string, err error) error {
	dir := filepath.Join(root, rel)
	return fmt.Errorf("папка %s не читается (%v): вложенный .git в ней не смонтировать только на чтение, а агент откроет её из VM. Верните права (chmod u+rx %q) или уберите её из проекта", dir, err, dir)
}

// ownedByUser reports whether the current user owns the file. msb runs as the
// user, so a folder of the user's that box cannot read the agent can still
// chmod open from the VM; one of another owner it cannot.
func ownedByUser(info fs.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return !ok || int(st.Uid) == os.Getuid()
}

// walk calls fn for every file, symlink and .git entry under root, and dir for
// every other directory below it, with the error when it cannot be listed: its
// contents then went unchecked. info is nil if even the folder's mode is gone.
func walk(root string, fn func(rel string, d fs.DirEntry, id fileID), dir func(rel string, info fs.FileInfo, err error)) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if path == root {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		isGit := d.Name() == ".git"
		if d.IsDir() && !isGit {
			// WalkDir calls again with the error when it cannot list the folder.
			info, ierr := d.Info()
			if ierr != nil {
				info = nil
			}
			dir(rel, info, err)
			return nil
		}
		if err != nil {
			return nil // gone since the folder was listed
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		fn(rel, d, statID(info))
		if d.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
}

// Report lists what the session changed that the host may execute later.
// A folder it cannot list is a finding of its own: the agent may have hidden
// its changes there with a chmod.
func (s *Snapshot) Report() ([]Finding, error) {
	var out []Finding
	deps := map[string]int{}
	unread := func(rel string) {
		out = append(out, Finding{Path: rel, Reason: "папка не читается — содержимое не проверено: верните права (chmod u+rx) и посмотрите её до запуска чего-либо"})
	}
	err := walk(s.root, func(rel string, d fs.DirEntry, id fileID) {
		before, existed := s.files[rel]
		if d.Name() == ".git" {
			// The root .git and the ones found at start are mounted read-only, but
			// the agent can still create a new one, or move a directory away and
			// put its own in place. git on the host runs what such a .git/config
			// names (core.fsmonitor, hooks) on a plain `git status`.
			if !existed || before.ino != id.ino || (!d.IsDir() && before != id) {
				out = append(out, Finding{Path: rel, Reason: "новый или подменённый .git: git на хосте выполнит команды из его config — удалите до любых git-команд в этой папке"})
			}
			return
		}
		if existed && before == id {
			return
		}
		if f, ok := escape(s.root, rel, id.mode, true); ok {
			out = append(out, f)
			return
		}
		if dep := depDir(rel); dep != "" {
			deps[dep]++
			return
		}
		if f, ok := classify(s.root, rel, id.mode, true); ok {
			out = append(out, f)
		}
	}, func(rel string, info fs.FileInfo, err error) {
		before, existed := s.dirs[rel]
		switch {
		case err != nil:
			// Another owner's folder, unreadable from the start and untouched: the
			// agent could not get in either.
			if !s.unreadable[rel] || info == nil || before != info.Mode() {
				unread(rel)
			}
		case info == nil, !existed, before == info.Mode():
		case depDir(rel) != "":
			deps[depDir(rel)]++
		default:
			out = append(out, Finding{Path: rel, Reason: fmt.Sprintf("права папки изменены: %v → %v", before.Perm(), info.Mode().Perm())})
		}
	})
	if err != nil {
		// The root itself: nothing was checked. A finding, not an error, so the
		// report is shown like any other.
		unread(".")
	}
	return withDeps(out, deps), nil
}

// escape reports a symlink pointing outside the working copy. It is asked
// before a dependency directory folds its changes into one line: such a link
// keeps its own finding, in vendor/ as anywhere else.
func escape(root, rel string, mode fs.FileMode, absInside bool) (Finding, bool) {
	if mode&fs.ModeSymlink == 0 {
		return Finding{}, false
	}
	return classify(root, rel, mode, absInside)
}

// classify tells whether one changed path is something the host may execute.
// absInside: an absolute symlink target under root is the same place on the host.
func classify(root, rel string, mode fs.FileMode, absInside bool) (Finding, bool) {
	path := filepath.Join(root, rel)
	if mode&fs.ModeSymlink != 0 {
		target, _ := os.Readlink(path)
		abs := target
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(filepath.Dir(path), target)
		} else if !absInside {
			return Finding{Path: rel, Reason: "симлинк наружу → " + target, Escape: true}, true
		}
		if !strings.HasPrefix(filepath.Clean(abs)+"/", root+"/") {
			return Finding{Path: rel, Reason: "симлинк наружу → " + target, Escape: true}, true
		}
		return Finding{}, false
	}
	for _, h := range hostExecuted {
		if h.re.MatchString(rel) {
			return Finding{Path: rel, Reason: h.reason}, true
		}
	}
	// Only regular files are read: a FIFO named x.go would hang the report.
	if strings.HasSuffix(rel, ".go") && mode.IsRegular() {
		if data, err := os.ReadFile(path); err == nil && goGenerate.Match(data) {
			return Finding{Path: rel, Reason: "//go:generate"}, true
		}
	}
	// Any other new or changed file with the exec bit: a script without a
	// known extension, a planted binary, or chmod +x on an existing file
	// (chmod moves ctime, so it is a change too).
	if mode.IsRegular() && mode.Perm()&0o111 != 0 {
		return Finding{Path: rel, Reason: "исполняемый файл"}, true
	}
	// A directory with HEAD, objects and refs is a repository without .git:
	// git commands run inside it read its config just the same.
	if filepath.Base(rel) == "HEAD" && isDir(filepath.Join(filepath.Dir(path), "objects")) && isDir(filepath.Join(filepath.Dir(path), "refs")) {
		return Finding{Path: filepath.Dir(rel), Reason: "похоже на bare-репозиторий: git внутри этой папки выполнит команды из её config"}, true
	}
	return Finding{}, false
}

// withDeps adds one finding per dependency directory and sorts the list.
func withDeps(out []Finding, deps map[string]int) []Finding {
	for dir, n := range deps {
		out = append(out, Finding{Path: dir, Reason: fmt.Sprintf("изменено файлов: %d — %s", n, depDirs[filepath.Base(dir)])})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// depDir returns the dependency directory a path lies in ("" if none).
func depDir(rel string) string {
	parts := strings.Split(rel, string(filepath.Separator))
	for i, p := range parts[:len(parts)-1] {
		if depDirs[p] != "" {
			return filepath.Join(parts[:i+1]...)
		}
	}
	return ""
}

func isDir(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}
