package sandbox

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"box/internal/config"
)

// GuestHome is where the personal layers are mounted read-only, one folder per agent.
const GuestHome = "/opt/box/home"

// HomeLayer is the agent's personal settings layer on the host: its own
// CLAUDE.md, skills, commands, settings.json. The image hook box-home copies it
// into the agent's home at every start, so the agent's changes stay in the VM.
func HomeLayer(agent string) string { return filepath.Join(config.Dir(), "home", agent) }

// maxHomeLayer caps the layer: every file is read at each start to look for secrets.
const maxHomeLayer = 32 << 20

// loginFiles are agents' own login files. Copied from the host they carry a
// refresh token, which the check for the session's secrets does not know of:
// box keeps only its own tokens.
var loginFiles = []string{".credentials.json", "auth.json"}

// homeLayerArgs mounts the personal layers of the given agents that exist.
// The folder is box's own (~/.config/box is never a working directory), and it
// goes in read-only: the agent cannot change what the next session gets.
func homeLayerArgs(cfg *config.Config, agents []string, secretEnv []string) ([]string, error) {
	var state []string
	for _, name := range agents {
		state = append(state, cfg.Agents[name].State...)
	}
	var args []string
	for _, name := range agents {
		if !config.AgentName.MatchString(name) {
			continue // the name is a path segment here
		}
		dir := HomeLayer(name)
		fi, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !fi.IsDir() {
			return nil, fmt.Errorf("личный слой %s должен быть папкой, а не симлинком или файлом", dir)
		}
		// msb refuses paths through symlinks, such as ~/.config from a dotfiles repository.
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, err
		}
		if err := checkHomeLayer(real, state, secretEnv); err != nil {
			return nil, fmt.Errorf("личный слой %s: %w", dir, err)
		}
		v, err := volume(real, GuestHome+"/"+name, fmt.Sprintf("ro,uid=%d,gid=%d", agentUID, agentUID))
		if err != nil {
			return nil, err
		}
		args = append(args, v...)
	}
	if len(args) > 0 {
		args = append(args, "-e", "BOX_HOME_LAYERS="+GuestHome)
	}
	return args, nil
}

// checkHomeLayer accepts plain files and folders only, none of them in the
// agent's state paths (those come from the project's volume) and none holding
// a real secret of the session: the layer is readable in the VM as it is.
func checkHomeLayer(dir string, state, secretEnv []string) error {
	var total int64
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil || rel == "." {
			return err
		}
		switch {
		case strings.ContainsAny(rel, "\n\r"):
			return fmt.Errorf("%q: имя с переводом строки", rel)
		case d.Type()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s — симлинк: в слое только обычные файлы и папки", rel)
		case !d.IsDir() && !d.Type().IsRegular():
			return fmt.Errorf("%s — не файл и не папка", rel)
		case slices.Contains(loginFiles, d.Name()):
			return fmt.Errorf("%s — файл входа агента: в VM агент входит через box, свой вход туда не нужен", rel)
		}
		vm := "~/" + filepath.ToSlash(rel)
		for _, s := range state {
			if vm == s || strings.HasPrefix(vm, s+"/") {
				return fmt.Errorf("%s — внутри %s: эта папка хранится в томе проекта (agents.<имя>.state)", rel, s)
			}
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if total += info.Size(); total > maxHomeLayer {
			return fmt.Errorf("больше %d МБ: каждый файл проверяется при старте, оставьте только настройки", maxHomeLayer>>20)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if containsSecret(string(data), secretEnv) {
			return fmt.Errorf("в %s настоящий секрет: слой виден в VM как есть", rel)
		}
		return nil
	})
}

// containsSecret reports whether text holds one of the session's real values
// ("VAR=value"), as is, URL-encoded or in base64 (standard or URL alphabet, at
// any offset: inside "Basic base64(user:token)" too). Short values are
// skipped: they would match by chance.
func containsSecret(text string, secretEnv []string) bool {
	for _, kv := range secretEnv {
		_, value, _ := strings.Cut(kv, "=")
		if len(value) < 8 {
			continue
		}
		forms := []string{value, url.QueryEscape(value), url.PathEscape(value)}
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
			forms = append(forms, base64Cores(enc, value)...)
		}
		for _, f := range forms {
			if strings.Contains(text, f) {
				return true
			}
		}
	}
	return false
}

// base64Cores returns the part of value's base64 that does not depend on the
// bytes around it, for each of the three offsets value can start at in a
// longer encoded string.
func base64Cores(enc *base64.Encoding, value string) []string {
	var out []string
	for k := range 3 {
		s := enc.EncodeToString(append(make([]byte, k), value...))
		// Characters carrying bits of the k leading bytes, and the last one
		// mixed with whatever follows, are left out.
		start, end := (8*k+5)/6, 8*(k+len(value))/6
		out = append(out, s[start:end])
	}
	return out
}
