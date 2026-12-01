package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"gopkg.in/yaml.v3"

	"box/internal/config"
	"box/internal/sandbox"
)

const toolsUsage = `box tools — CLI-инструменты в песочнице

  box tools                       инструменты: установлен ли, какие сервисы нужны и есть ли токены
  box tools add <имя>             поставить инструмент из конфига (tools: в box.yaml)
  box tools add <имя> --url U --sha256 S [--bin путь/в/архиве] [--dir] --description "…" [--service s1,s2]
                                  свой инструмент: сборка linux/arm64 — бинарник, .tar.gz, .tar.xz или .zip;
                                  --dir — распаковать архив целиком (инструменту нужны файлы рядом)
  box tools rm <имя>              убрать инструмент

Бинарники лежат в ~/.box/tools/bin, инструменты-папки — в ~/.box/tools/pkg. Всё это монтируется
во все VM только на чтение (/opt/box/tools/bin в PATH). Агент узнаёт о них из своего файла
инструкций. Токен для инструмента — токен учётки агента, а не личный: box service add и box login.
`

var toolsCommands = []command{
	{run: noArgs(toolsList)},
	{name: "list", run: noArgs(toolsList)},
	{name: "add", run: toolsAdd},
	{name: "rm", run: oneName("box tools rm <имя>", toolsRemove)},
}

// toolsClient downloads tools. A stalled mirror must not hang box.
var toolsClient = &http.Client{Timeout: 10 * time.Minute}

func toolsBin() string { return filepath.Join(sandbox.ToolsDir(), "bin") }

// toolsPkg holds the tools unpacked whole (dir: true): pkg/<name>.
func toolsPkg() string { return filepath.Join(sandbox.ToolsDir(), "pkg") }

// toolsFile keeps the tools of box tools add --url.
func toolsFile() string { return filepath.Join(config.Dir(), "box.d", "tools.yaml") }

func toolsList() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if len(cfg.Tools) == 0 {
		fmt.Println("инструментов нет: box tools add <имя> --url … --sha256 … (box tools help)")
		return nil
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ИНСТРУМЕНТ\tСОСТОЯНИЕ\tСЕРВИСЫ\tОПИСАНИЕ")
	for _, name := range slices.Sorted(maps.Keys(cfg.Tools)) {
		t := cfg.Tools[name]
		state := "не установлен: box tools add " + name
		if _, err := os.Stat(filepath.Join(toolsBin(), name)); err == nil {
			state = "установлен"
			// The config may name another release than the one on disk: the
			// agent would read a description of a version it does not have.
			if sum, err := os.ReadFile(toolSumFile(name)); err == nil && strings.TrimSpace(string(sum)) != t.SHA256 {
				state = "устарел: в конфиге другая версия (sha256), box tools add " + name
			}
		}
		var services []string
		for _, s := range t.Services {
			mark := s
			if ok, err := hasToken(cfg.Services[s]); err == nil && !ok {
				mark += " (нет токена: box login " + cfg.Services[s].Secret + ")"
			}
			services = append(services, mark)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, state, dash(strings.Join(services, ", ")), t.Description)
	}
	return tw.Flush()
}

type userTools struct {
	Tools map[string]config.Tool `yaml:"tools"`
}

func updateTools(change func(*userTools) error) (*config.Config, error) {
	return updateBoxd(toolsFile(), "# Инструменты из box tools add. Можно править руками: формат тот же, что tools: в box.yaml.\n", change)
}

// checkTools loads the config as if change were applied to the tools file,
// without writing it.
func checkTools(change func(*userTools) error) error {
	file := toolsFile()
	old, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	out, err := changeTools(file, old, change)
	if err != nil {
		return err
	}
	if _, err := config.LoadWith(map[string][]byte{filepath.Base(file): out}); err != nil {
		return fmt.Errorf("%w\n%s не изменён", err, file)
	}
	return nil
}

// changeTools applies change to the content of the tools file.
func changeTools(file string, old []byte, change func(*userTools) error) ([]byte, error) {
	var u userTools
	if err := yaml.Unmarshal(old, &u); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if u.Tools == nil {
		u.Tools = map[string]config.Tool{}
	}
	if err := change(&u); err != nil {
		return nil, err
	}
	out, err := yaml.Marshal(u)
	if err != nil {
		return nil, err
	}
	return append([]byte("# Инструменты из box tools add. Можно править руками: формат тот же, что tools: в box.yaml.\n"), out...), nil
}

func toolsAdd(args []string) error {
	fs := flag.NewFlagSet("tools add", flag.ContinueOnError)
	var t config.Tool
	var services string
	fs.StringVar(&t.URL, "url", "", "https-адрес сборки linux/arm64: бинарник, .tar.gz, .tar.xz или .zip")
	fs.StringVar(&t.SHA256, "sha256", "", "sha256 скачанного файла (из checksums релиза)")
	fs.StringVar(&t.Bin, "bin", "", "путь к бинарнику внутри архива (по умолчанию — файл с именем инструмента)")
	fs.BoolVar(&t.Dir, "dir", false, "распаковать архив целиком в ~/.box/tools/pkg/<имя>: инструменту нужны файлы рядом")
	fs.StringVar(&t.Description, "description", "", "что это за инструмент (видит агент)")
	fs.StringVar(&services, "service", "", "сервисы, к которым ходит инструмент (через запятую)")
	name, err := nameAndFlags(fs, args, `box tools add <имя> [--url U --sha256 S --description "…"]`)
	if err != nil {
		return err
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if !config.ToolName.MatchString(name) {
		return fmt.Errorf("имя инструмента — команда в VM: строчные латинские буквы, цифры, _ и -: %q", name)
	}
	t.SHA256 = strings.ToLower(t.SHA256)
	t.Services = splitList(services)
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	custom := t.URL != ""
	if !custom {
		known, ok := cfg.Tools[name]
		if !ok {
			return fmt.Errorf("инструмента %q нет в конфиге: укажите --url, --sha256 и --description", name)
		}
		t = known
	} else if strings.TrimSpace(t.Description) == "" {
		return errors.New("--description обязателен: по нему агент понимает, зачем инструмент")
	} else if known, ok := cfg.Tools[name]; ok && known.Dir && !given["dir"] {
		// A new release of a folder tool (aws-cli, a JVM) is still a folder:
		// without --dir it would lose the files beside its binary.
		t.Dir = true
	}
	set := func(u *userTools) error { u.Tools[name] = t; return nil }
	// The config is checked before the download, so a wrong sha256 or service
	// fails at once. It is written only after the install: a failed update must
	// keep the old entry, or the old binary would stay in the VM undescribed.
	if custom {
		if err := checkTools(set); err != nil {
			return err
		}
	}
	if err := installTool(name, t, toolsClient); err != nil {
		return err
	}
	if custom {
		if _, err := updateTools(set); err != nil {
			return fmt.Errorf("%s установлен, но запись не сохранена (повторите box tools add): %w", name, err)
		}
	}
	fmt.Fprintf(os.Stderr, "box: %s установлен в %s, в VM — %s/bin/%s (только чтение)\n", name, toolsBin(), sandbox.GuestTools, name)
	for _, s := range t.Services {
		if ok, _ := hasToken(cfg.Services[s]); !ok {
			fmt.Fprintf(os.Stderr, "  нужен токен учётки агента (не личный): box login %s\n", cfg.Services[s].Secret)
		}
	}
	return nil
}

// toolSumFile keeps the sha256 of the installed download, outside the tools
// folder that the VM sees: box tools compares it with the config.
func toolSumFile(name string) string { return filepath.Join(stateDir(), "tools", name+".sha256") }

// installTool downloads the tool, checks its sha256 and puts the binary into
// the tools directory. Nothing is unpacked or written there before the check
// passes, and the installed version is replaced only by a complete new one.
func installTool(name string, t config.Tool, client *http.Client) error {
	if err := recoverTool(name); err != nil {
		return err
	}
	if err := installToolFiles(name, t, client); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(toolSumFile(name)), 0o700); err != nil {
		return err
	}
	return os.WriteFile(toolSumFile(name), []byte(t.SHA256+"\n"), 0o600)
}

// recoverTool finishes what an interrupted install of the tool left: a folder
// swapped out (pkg/.<name>.*.old) with nothing in its place goes back, and
// unfinished copies (.new, .link, downloads) go away.
func recoverTool(name string) error {
	olds, _ := filepath.Glob(filepath.Join(toolsPkg(), "."+name+".*.old"))
	dst := filepath.Join(toolsPkg(), name)
	if _, err := os.Lstat(dst); errors.Is(err, os.ErrNotExist) && len(olds) > 0 {
		if err := os.Rename(olds[len(olds)-1], dst); err != nil {
			return err
		}
		olds = olds[:len(olds)-1]
	}
	stale, _ := filepath.Glob(filepath.Join(toolsPkg(), "."+name+".*.new*"))
	for _, pattern := range []string{"*.download", "*.bin"} {
		more, _ := filepath.Glob(filepath.Join(toolsBin(), "."+name+"."+pattern))
		stale = append(stale, more...)
	}
	for _, p := range append(olds, stale...) {
		if err := os.RemoveAll(p); err != nil {
			return err
		}
	}
	return nil
}

func installToolFiles(name string, t config.Tool, client *http.Client) error {
	kind, err := config.ToolArchive(t.URL)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(toolsBin(), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(toolsBin(), "."+name+".*.download")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	fmt.Fprintf(os.Stderr, "box: скачиваю %s\n", t.URL)
	resp, err := client.Get(t.URL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", t.URL, resp.Status)
	}
	const maxSize = 512 << 20
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, maxSize+1))
	if err != nil {
		return err
	}
	if n > maxSize {
		return fmt.Errorf("%s: больше %d МБ", t.URL, maxSize>>20)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != t.SHA256 {
		return fmt.Errorf("sha256 не совпал: ожидался %s, скачан %s — файл не установлен", t.SHA256, got)
	}
	want := t.Bin
	if want == "" {
		want = name
	}
	if t.Dir {
		if kind == "" {
			return errors.New("--dir — только для архива (.tar.gz, .tar.xz, .zip)")
		}
		return installToolDir(name, want, kind, tmp, n)
	}
	out, err := os.CreateTemp(toolsBin(), "."+name+".*.bin")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	if kind != "" {
		if err := extractOne(tmp, n, kind, want, out); err != nil {
			return err
		}
	} else if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	} else if _, err := io.Copy(out, tmp); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Chmod(out.Name(), 0o755); err != nil {
		return err
	}
	if err := os.Rename(out.Name(), filepath.Join(toolsBin(), name)); err != nil {
		return err
	}
	// The tool may have been a folder before.
	return os.RemoveAll(filepath.Join(toolsPkg(), name))
}

// installToolDir unpacks the archive into pkg/<name> and links bin/<name> to
// the command there. The archive is unpacked and checked in a folder beside;
// the old version is swapped out only after that, by renames.
func installToolDir(name, want, kind string, archive *os.File, size int64) error {
	if err := os.MkdirAll(toolsPkg(), 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(toolsPkg(), "."+name+".*.new")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	// MkdirTemp makes 0700, and the VM user is not the owner.
	if err := os.Chmod(stage, 0o755); err != nil {
		return err
	}
	if err := unpackArchive(archive, size, kind, stage); err != nil {
		return err
	}
	bin, err := findBin(stage, want)
	if err != nil {
		return err
	}
	// Relative: the tools folder is mounted at another path in the VM.
	link := stage + ".link"
	if err := os.Symlink(path.Join("..", "pkg", name, bin), link); err != nil {
		return err
	}
	defer os.Remove(link)
	dst := filepath.Join(toolsPkg(), name)
	old := ""
	if _, err := os.Lstat(dst); err == nil {
		old = strings.TrimSuffix(stage, ".new") + ".old"
		if err := os.Rename(dst, old); err != nil {
			return err
		}
	}
	// Interrupted from here on, recoverTool puts the old folder back on the
	// next install. A failure here puts it back at once.
	if err := os.Rename(stage, dst); err != nil {
		if old != "" {
			_ = os.Rename(old, dst)
		}
		return err
	}
	if err := os.Rename(link, filepath.Join(toolsBin(), name)); err != nil {
		// bin/<name> is what it was: give it the folder it was made for.
		_ = os.Rename(dst, stage)
		if old != "" {
			_ = os.Rename(old, dst)
		}
		return err
	}
	if old != "" {
		return os.RemoveAll(old)
	}
	return nil
}

func toolsRemove(name string) error {
	if !config.ToolName.MatchString(name) {
		return fmt.Errorf("имя инструмента: %q", name)
	}
	// Leftovers of an interrupted install go too.
	if err := recoverTool(name); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(toolsBin(), name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = os.Remove(toolSumFile(name))
	// A --dir tool keeps its files in pkg/<name>.
	if err := os.RemoveAll(filepath.Join(toolsPkg(), name)); err != nil {
		return err
	}
	// The file is rewritten only if it has the tool: a tool from box.yaml is not there.
	if data, rerr := os.ReadFile(toolsFile()); rerr == nil {
		var u userTools
		if err := yaml.Unmarshal(data, &u); err != nil {
			return fmt.Errorf("%s: %w", toolsFile(), err)
		}
		if _, ok := u.Tools[name]; ok {
			if _, err := updateTools(func(u *userTools) error { delete(u.Tools, name); return nil }); err != nil {
				return err
			}
		}
	}
	fmt.Fprintf(os.Stderr, "box: %s убран (в VM пропадёт со следующей сессии)\n", name)
	return nil
}
