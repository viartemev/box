package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSource(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     source
		wantErr  bool
	}{
		{
			name: "всё, что пишет install.sh",
			in:   "path=/Users/me/box\ncommit=0123abcd\nbranch=main\nremote=git@gitlab.example:me/box.git\n",
			want: source{Path: "/Users/me/box", Commit: "0123abcd", Branch: "main", Remote: "git@gitlab.example:me/box.git"},
		},
		{
			name: "detached HEAD и без remote",
			in:   "path=/Users/me/box\ncommit=0123abcd\nbranch=\nremote=\n",
			want: source{Path: "/Users/me/box", Commit: "0123abcd"},
		},
		{
			name: "комментарии, пустые строки и новые ключи пропускаются",
			in:   "# box\n\npath=/Users/me/my box\nfuture=1\n",
			want: source{Path: "/Users/me/my box"},
		},
		{
			name: "пробелы вокруг значения",
			in:   "path = /Users/me/box \ncommit= 0123abcd\nbranch = main\n",
			want: source{Path: "/Users/me/box", Commit: "0123abcd", Branch: "main"},
		},
		{name: "нет пути", in: "commit=0123abcd\n", wantErr: true},
		{name: "путь не абсолютный", in: "path=box\n", wantErr: true},
		{name: "строка без =", in: "path=/Users/me/box\nмусор\n", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSource(strings.NewReader(tc.in))
			if (err != nil) != tc.wantErr {
				t.Fatalf("ошибка %v, ждали ошибку: %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestVersionShowsClone(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var out bytes.Buffer
	printVersion(&out)
	if !strings.Contains(out.String(), "./install.sh") {
		t.Errorf("без ~/.box/state/source нужна подсказка про install.sh:\n%s", &out)
	}
	if _, err := readSource(); !errors.Is(err, errNoSource) {
		t.Errorf("readSource без файла: %v", err)
	}

	os.MkdirAll(stateDir(), 0o700)
	os.WriteFile(sourceFile(), []byte("path=/Users/me/box\ncommit=0123456789abcdef0123\nbranch=main\nremote=git@gitlab.example:me/box.git\n"), 0o644)
	out.Reset()
	printVersion(&out)
	for _, s := range []string{"/Users/me/box", "main", "0123456789ab", "git@gitlab.example:me/box.git"} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("в выводе нет %q:\n%s", s, &out)
		}
	}
}

// gitRun runs git in dir and fails the test on error.
func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commitFile writes a file in repo and commits it.
func commitFile(t *testing.T, repo, name, content string) {
	t.Helper()
	path := filepath.Join(repo, name)
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "add", name)
	gitRun(t, repo, "commit", "-q", "-m", "change "+name)
}

// upgradeRepos makes an upstream (a bare repository), the user's clone of it
// and a second clone that pushes new commits upstream, as a maintainer would.
func upgradeRepos(t *testing.T) (clone, maintainer string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("нет git")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	up := filepath.Join(home, "up.git")
	clone, maintainer = filepath.Join(home, "box"), filepath.Join(home, "maintainer")
	gitRun(t, home, "init", "-q", "--bare", "-b", "main", up)
	gitRun(t, home, "clone", "-q", up, maintainer)
	commitFile(t, maintainer, "install.sh", "v1\n")
	commitFile(t, maintainer, "images/base/Dockerfile", "v1\n")
	gitRun(t, maintainer, "push", "-q", "origin", "main")
	gitRun(t, home, "clone", "-q", up, clone)
	return clone, maintainer
}

func TestUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name     string
		prepare  func(t *testing.T, clone, maintainer string)
		check    bool
		decline  bool
		wantErr  string // empty: no error
		wantOut  []string
		noOut    []string // must not be said
		upgraded bool     // the clone is fast-forwarded and install.sh is run
	}{
		{
			name: "чистый клон, перемотка и install.sh",
			prepare: func(t *testing.T, clone, m string) {
				commitFile(t, m, "cmd/box/main.go", "v2\n")
				gitRun(t, m, "push", "-q")
			},
			wantOut:  []string{"change cmd/box/main.go", "origin/main"},
			noOut:    []string{"изменились образы", "изменился install.sh"},
			upgraded: true,
		},
		{
			name: "изменились образы и install.sh — об этом сказано",
			prepare: func(t *testing.T, clone, m string) {
				commitFile(t, m, "images/base/Dockerfile", "v2\n")
				commitFile(t, m, "install.sh", "v2\n")
				gitRun(t, m, "push", "-q")
			},
			wantOut:  []string{"изменились образы", "изменился install.sh"},
			upgraded: true,
		},
		{
			name:    "новых коммитов нет",
			prepare: func(t *testing.T, clone, m string) {},
			wantOut: []string{"новых коммитов нет"},
		},
		{
			name: "незакоммиченные изменения — отказ",
			prepare: func(t *testing.T, clone, m string) {
				commitFile(t, m, "cmd/box/main.go", "v2\n")
				gitRun(t, m, "push", "-q")
				os.WriteFile(filepath.Join(clone, "install.sh"), []byte("свой\n"), 0o644)
			},
			wantErr: "незакоммиченные",
		},
		{
			name: "неотслеживаемый файл — тоже отказ",
			prepare: func(t *testing.T, clone, m string) {
				commitFile(t, m, "cmd/box/main.go", "v2\n")
				gitRun(t, m, "push", "-q")
				os.WriteFile(filepath.Join(clone, "notes.txt"), []byte("x\n"), 0o644)
			},
			wantErr: "незакоммиченные",
		},
		{
			name: "свой коммит в ветке — перемотать нельзя",
			prepare: func(t *testing.T, clone, m string) {
				commitFile(t, m, "cmd/box/main.go", "v2\n")
				gitRun(t, m, "push", "-q")
				commitFile(t, clone, "local.txt", "x\n")
			},
			wantErr: "разошлась",
		},
		{
			name: "detached HEAD — отказ",
			prepare: func(t *testing.T, clone, m string) {
				gitRun(t, clone, "checkout", "-q", "--detach")
			},
			wantErr: "detached",
		},
		{
			name: "ветка без upstream — отказ",
			prepare: func(t *testing.T, clone, m string) {
				gitRun(t, clone, "switch", "-q", "-c", "local")
			},
			wantErr: "нет upstream",
		},
		{
			name: "любая ветка с upstream годится",
			prepare: func(t *testing.T, clone, m string) {
				gitRun(t, m, "push", "-q", "origin", "main:next")
				gitRun(t, clone, "fetch", "-q")
				gitRun(t, clone, "switch", "-q", "-c", "next", "--track", "origin/next")
				commitFile(t, m, "cmd/box/main.go", "v2\n")
				gitRun(t, m, "push", "-q", "origin", "main:next")
			},
			wantOut:  []string{"origin/next"},
			upgraded: true,
		},
		{
			name: "--check только показывает",
			prepare: func(t *testing.T, clone, m string) {
				commitFile(t, m, "cmd/box/main.go", "v2\n")
				gitRun(t, m, "push", "-q")
			},
			check:   true,
			wantOut: []string{"change cmd/box/main.go", "box upgrade"},
		},
		{
			name: "--check и с незакоммиченными изменениями",
			prepare: func(t *testing.T, clone, m string) {
				commitFile(t, m, "cmd/box/main.go", "v2\n")
				gitRun(t, m, "push", "-q")
				os.WriteFile(filepath.Join(clone, "notes.txt"), []byte("x\n"), 0o644)
			},
			check:   true,
			wantOut: []string{"change cmd/box/main.go", "notes.txt"},
		},
		{
			name: "клон обновлён руками — install.sh без перемотки",
			prepare: func(t *testing.T, clone, m string) {
				commitFile(t, m, "cmd/box/main.go", "v2\n")
				gitRun(t, m, "push", "-q")
				gitRun(t, clone, "pull", "-q", "--ff-only")
			},
			wantOut:  []string{"новых коммитов нет, но установлен box из"},
			upgraded: true,
		},
		{
			name: "клон обновлён руками, --check только показывает",
			prepare: func(t *testing.T, clone, m string) {
				commitFile(t, m, "cmd/box/main.go", "v2\n")
				gitRun(t, m, "push", "-q")
				gitRun(t, clone, "pull", "-q", "--ff-only")
			},
			check:   true,
			wantOut: []string{"установлен box из", "box upgrade"},
		},
		{
			name: "клон обновлён руками, отказ в подтверждении",
			prepare: func(t *testing.T, clone, m string) {
				commitFile(t, m, "cmd/box/main.go", "v2\n")
				gitRun(t, m, "push", "-q")
				gitRun(t, clone, "pull", "-q", "--ff-only")
			},
			decline: true,
			wantErr: "отменено",
		},
		{
			name: "отказ в подтверждении",
			prepare: func(t *testing.T, clone, m string) {
				commitFile(t, m, "cmd/box/main.go", "v2\n")
				gitRun(t, m, "push", "-q")
			},
			decline: true,
			wantErr: "отменено",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clone, maintainer := upgradeRepos(t)
			// box was installed from the clone as it was cloned.
			built := gitRun(t, clone, "rev-parse", "HEAD")
			tc.prepare(t, clone, maintainer)
			before := gitRun(t, clone, "rev-parse", "HEAD")
			var out bytes.Buffer
			var installed []string
			u := upgrader{dir: clone, installed: built, out: &out, install: func(dir string) error {
				installed = append(installed, dir)
				return nil
			}}
			if tc.decline {
				u.confirm = func(string) (bool, error) { return false, nil }
			}
			err := u.run(tc.check)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("ошибка: %v\n%s", err, &out)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("ошибка %v, ждали с %q", err, tc.wantErr)
			}
			for _, s := range tc.wantOut {
				if !strings.Contains(out.String(), s) {
					t.Errorf("в выводе нет %q:\n%s", s, &out)
				}
			}
			for _, s := range tc.noOut {
				if strings.Contains(out.String(), s) {
					t.Errorf("в выводе лишнее %q:\n%s", s, &out)
				}
			}
			after := gitRun(t, clone, "rev-parse", "HEAD")
			if tc.upgraded {
				if want := gitRun(t, clone, "rev-parse", "@{u}"); after != want {
					t.Errorf("клон на %s, ждали %s", after, want)
				}
				if len(installed) != 1 || installed[0] != clone {
					t.Errorf("install.sh запущен: %v, ждали один раз в %s", installed, clone)
				}
				return
			}
			if after != before {
				t.Errorf("клон сдвинулся: %s → %s", before, after)
			}
			if len(installed) != 0 {
				t.Errorf("install.sh запущен без обновления: %v", installed)
			}
		})
	}
}

func TestUpgradeWithoutClone(t *testing.T) {
	u := upgrader{dir: filepath.Join(t.TempDir(), "nope"), out: &bytes.Buffer{}, install: func(string) error {
		t.Fatal("install.sh без клона")
		return nil
	}}
	if err := u.run(false); err == nil || !strings.Contains(err.Error(), "клона box нет") {
		t.Errorf("ошибка: %v", err)
	}
}
