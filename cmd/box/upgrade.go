package main

import (
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// source is where the installed box was built from, as install.sh recorded it
// in ~/.box/state/source. There are no binary releases: box is updated from
// the user's own clone, and this file is how box finds it again.
type source struct {
	Path   string // the clone
	Commit string // git rev-parse HEAD at install time
	Branch string // empty on a detached HEAD
	Remote string // URL of the branch's remote
}

func sourceFile() string { return filepath.Join(stateDir(), "source") }

// parseSource reads key=value lines. Unknown keys are skipped, so that a newer
// install.sh may add some without breaking an older box.
func parseSource(r io.Reader) (source, error) {
	var s source
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return source{}, fmt.Errorf("строка без «=»: %q", line)
		}
		// "path = /x" is the same as "path=/x": a space would otherwise make the
		// path relative, or end up in the git command's arguments.
		value = strings.TrimSpace(value)
		switch strings.TrimSpace(key) {
		case "path":
			s.Path = value
		case "commit":
			s.Commit = value
		case "branch":
			s.Branch = value
		case "remote":
			s.Remote = value
		}
	}
	if err := sc.Err(); err != nil {
		return source{}, err
	}
	if !filepath.IsAbs(s.Path) {
		return source{}, fmt.Errorf("нет пути клона (path=…) или он не абсолютный: %q", s.Path)
	}
	return s, nil
}

var errNoSource = errors.New("не знаю, где клон box: выполните ./install.sh из клона, он запомнит путь")

func readSource() (source, error) {
	f, err := os.Open(sourceFile())
	if errors.Is(err, os.ErrNotExist) {
		return source{}, errNoSource
	}
	if err != nil {
		return source{}, err
	}
	defer f.Close()
	s, err := parseSource(f)
	if err != nil {
		return source{}, fmt.Errorf("%s: %w", sourceFile(), err)
	}
	return s, nil
}

func printVersion(w io.Writer) {
	fmt.Fprintln(w, "box", version)
	s, err := readSource()
	if err != nil {
		if brewInstall() {
			fmt.Fprintln(w, "  установка из пакета (Homebrew): обновление — brew upgrade box")
			return
		}
		fmt.Fprintln(w, "  клон неизвестен:", err)
		return
	}
	branch := s.Branch
	if branch == "" {
		branch = "без ветки"
	}
	fmt.Fprintf(w, "  собран из %s (%s, коммит %s)\n", s.Path, branch, short(s.Commit))
	if s.Remote != "" {
		fmt.Fprintf(w, "  remote: %s\n", s.Remote)
	}
}

// brewInstall says box came from a Homebrew keg: there is no clone to pull and
// install.sh to run there, `brew upgrade box` is the update.
func brewInstall() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	return strings.Contains(exe, "/Cellar/box/") || strings.Contains(exe, "/homebrew/opt/box/")
}

func short(commit string) string {
	if len(commit) > 12 {
		return commit[:12]
	}
	return commit
}

func upgradeCommand(args []string) error {
	fs := flag.NewFlagSet("upgrade", flag.ContinueOnError)
	check := fs.Bool("check", false, "только проверить, есть ли новые коммиты: ничего не менять")
	assumeYes := fs.Bool("yes", false, "обновить без вопроса")
	if _, err := parseFlags(fs, args, 0); err != nil {
		return err
	}
	// У пакетной установки нет клона: тянуть git и запускать install.sh нечем.
	if brewInstall() {
		fmt.Println("box поставлен из пакета: обновление — brew upgrade box")
		return nil
	}
	s, err := readSource()
	if err != nil {
		return err
	}
	u := upgrader{dir: s.Path, installed: s.Commit, out: os.Stderr, install: runInstall}
	if !*assumeYes {
		u.confirm = func(q string) (bool, error) {
			// /dev/null passes isTerminal (it is a character device) and reads
			// as an empty answer, which yes() takes for consent: an answer
			// counts only if a whole line was typed.
			if isTerminal() {
				fmt.Fprint(os.Stderr, q)
				if line, err := bufio.NewReader(os.Stdin).ReadString('\n'); err == nil {
					return yes(strings.TrimSpace(line)), nil
				}
				fmt.Fprintln(os.Stderr)
			}
			return false, errors.New("нужно подтверждение: запустите в терминале или с --yes")
		}
	}
	return u.run(*check)
}

// upgrader brings the user's clone up to its upstream and reinstalls box from
// it. It runs git and install.sh in that clone and nowhere else.
type upgrader struct {
	dir       string
	installed string // the commit box was built from; empty when unknown
	out       io.Writer
	confirm   func(question string) (bool, error) // nil: no question
	install   func(dir string) error
}

func (u upgrader) run(check bool) error {
	if fi, err := os.Stat(u.dir); err != nil || !fi.IsDir() {
		return fmt.Errorf("клона box нет в %s: склонируйте заново и выполните ./install.sh", u.dir)
	}
	if _, err := u.git("rev-parse", "--git-dir"); err != nil {
		return fmt.Errorf("%s — не git-репозиторий: %w", u.dir, err)
	}
	dirty, err := u.git("status", "--porcelain")
	if err != nil {
		return err
	}
	// Merging or running install.sh over local edits would build something
	// that is neither the user's version nor upstream's.
	if dirty != "" && !check {
		return fmt.Errorf("в клоне %s есть незакоммиченные изменения — не обновляю:\n%s\n  закоммитьте или уберите их (git stash -u) и повторите", u.dir, indent(dirty))
	}
	branch, err := u.git("symbolic-ref", "-q", "--short", "HEAD")
	if err != nil || branch == "" {
		return fmt.Errorf("в клоне %s не ветка, а отдельный коммит (detached HEAD): git switch main", u.dir)
	}
	upstream, err := u.git("rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
	if err != nil {
		return fmt.Errorf("у ветки %s в %s нет upstream, обновлять не из чего: git branch --set-upstream-to=origin/main", branch, u.dir)
	}
	fmt.Fprintf(u.out, "box: клон %s, ветка %s → %s\n", u.dir, branch, upstream)
	if dirty != "" {
		fmt.Fprintf(u.out, "box: в клоне есть незакоммиченные изменения, box upgrade не обновит, пока их не убрать:\n%s\n", indent(dirty))
	}
	if err := u.gitTo(u.out, "fetch", "--quiet"); err != nil {
		return fmt.Errorf("git fetch: %w", err)
	}
	incoming, err := u.git("log", "--oneline", "HEAD..@{u}")
	if err != nil {
		return err
	}
	if incoming == "" {
		return u.reinstall(check)
	}
	fmt.Fprintf(u.out, "box: новые коммиты в %s:\n%s\n", upstream, indent(incoming))
	changed, err := u.git("diff", "--name-only", "HEAD", "@{u}", "--", "images", "install.sh")
	if err != nil {
		return err
	}
	if strings.Contains("\n"+changed, "\nimages/") {
		fmt.Fprintln(u.out, "box: изменились образы (images/): install.sh пересоберёт их, если запущен Docker; иначе потом box images build")
	}
	if strings.Contains("\n"+changed+"\n", "\ninstall.sh\n") {
		fmt.Fprintln(u.out, "box: изменился install.sh: git -C "+u.dir+" diff HEAD @{u} -- install.sh")
	}
	// A local commit on the branch would need a merge or a rebase: that is the
	// user's call, not something to do on the way to an install.
	if _, err := u.git("merge-base", "--is-ancestor", "HEAD", "@{u}"); err != nil {
		return fmt.Errorf("ветка %s разошлась с %s (есть свои коммиты) — перемотать нельзя. Обновите клон сами и выполните ./install.sh", branch, upstream)
	}
	if check {
		fmt.Fprintln(u.out, "box: обновить: box upgrade")
		return nil
	}
	if err := u.ask("Обновить клон и запустить ./install.sh? [Y/n] "); err != nil {
		return err
	}
	if err := u.gitTo(u.out, "merge", "--ff-only", "--quiet", "@{u}"); err != nil {
		return fmt.Errorf("git merge --ff-only: %w", err)
	}
	fmt.Fprintln(u.out, "box: клон обновлён, запускаю ./install.sh")
	return u.install(u.dir)
}

// reinstall handles a clone with nothing to fetch. It may still be ahead of
// the installed box: the user ran git pull in it, and box upgrade then had no
// commits to show and installed nothing.
func (u upgrader) reinstall(check bool) error {
	head, err := u.git("rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if u.installed == "" || u.installed == head {
		fmt.Fprintln(u.out, "box: новых коммитов нет")
		return nil
	}
	fmt.Fprintf(u.out, "box: новых коммитов нет, но установлен box из %s, а клон на %s\n", short(u.installed), short(head))
	if check {
		fmt.Fprintln(u.out, "box: поставить из клона: box upgrade")
		return nil
	}
	if err := u.ask("Запустить ./install.sh? [Y/n] "); err != nil {
		return err
	}
	fmt.Fprintln(u.out, "box: запускаю ./install.sh")
	return u.install(u.dir)
}

func (u upgrader) ask(question string) error {
	if u.confirm == nil {
		return nil
	}
	ok, err := u.confirm(question)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("обновление отменено")
	}
	return nil
}

// gitCmd is git in the clone. Variables that point git at another repository
// (set, say, when box is run from a git hook) would win over -C.
func (u upgrader) gitCmd(args ...string) *exec.Cmd {
	cmd := exec.Command("git", append([]string{"-C", u.dir}, args...)...)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY":
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	return cmd
}

// git runs git in the clone and returns its stdout without the final newline.
func (u upgrader) git(args ...string) (string, error) {
	var out, errOut bytes.Buffer
	cmd := u.gitCmd(args...)
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(errOut.String()); msg != "" {
			return "", fmt.Errorf("git %s: %s", args[0], msg)
		}
		return "", err
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

// gitTo runs git with its output shown: fetch may ask for an SSH key passphrase.
func (u upgrader) gitTo(w io.Writer, args ...string) error {
	cmd := u.gitCmd(args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, w, w
	return cmd.Run()
}

// runInstall replaces box with the clone's install.sh: it rebuilds box, and
// the images when Docker is up, and records the new commit in
// ~/.box/state/source. Exec rather than a child process, because install.sh
// overwrites the very binary that would be waiting for it.
func runInstall(dir string) error {
	if err := os.Chdir(dir); err != nil {
		return err
	}
	script := filepath.Join(dir, "install.sh")
	// BOX_UPGRADE: install.sh runs box setup without its questions, the choices stay.
	return syscall.Exec(script, []string{script}, append(os.Environ(), "BOX_UPGRADE=1"))
}

func indent(s string) string {
	return "  " + strings.ReplaceAll(s, "\n", "\n  ")
}
