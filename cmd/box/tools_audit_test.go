package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// .tar.xz through xz itself, as on Linux, where GNU tar has no "@-".
func TestTarXzThroughXz(t *testing.T) {
	if _, err := exec.LookPath("xz"); err != nil {
		t.Skip("нет xz")
	}
	old := unxzCommand
	unxzCommand = func() []string { return []string{"xz", "-d", "-c"} }
	t.Cleanup(func() { unxzCommand = old })
	plain := makeTar(t, []testEntry{{name: "vault_1/vault", mode: 0o755, body: "#!/bin/sh\necho vault\n"}})
	cmd := exec.Command("xz", "-c")
	cmd.Stdin = bytes.NewReader(plain)
	packed, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	tool, client := serveTool("vault.tar.xz", packed)
	if err := installTool("vault", tool, client); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(toolsBin(), "vault")); got != "#!/bin/sh\necho vault\n" {
		t.Errorf("%q", got)
	}
	// Not an xz stream: the error names the program.
	tool, client = serveTool("bad.tar.xz", []byte("not xz"))
	if err := installTool("bad", tool, client); err == nil || !strings.Contains(err.Error(), "xz") {
		t.Errorf("битый архив: %v", err)
	}
}

// A bare name must point at one file: a man page or a completion script of
// the same name must not become the binary.
func TestExtractOneByBareName(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	withDoc := makeTarGz(t, []testEntry{
		{name: "share/man/vault", mode: 0o644, body: "man page"},
		{name: "bin/vault", mode: 0o755, body: "binary"},
	})
	tool, client := serveTool("vault.tar.gz", withDoc)
	if err := installTool("vault", tool, client); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(toolsBin(), "vault")); got != "binary" {
		t.Errorf("взят не исполняемый файл: %q", got)
	}
	twoBins := makeZip(t, []testEntry{
		{name: "linux/vault", mode: 0o755, body: "a"},
		{name: "darwin/vault", mode: 0o755, body: "b"},
	})
	tool, client = serveTool("vault.zip", twoBins)
	err := installTool("vault", tool, client)
	if err == nil || !strings.Contains(err.Error(), "несколько файлов vault") {
		t.Errorf("два бинарника: %v", err)
	}
	if got := readFile(t, filepath.Join(toolsBin(), "vault")); got != "binary" {
		t.Errorf("установленная версия изменена: %q", got)
	}
}

// A binary over the limit is an error, not a silently cut file.
func TestExtractOneOverLimit(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	old := maxExtracted
	maxExtracted = 4
	t.Cleanup(func() { maxExtracted = old })
	big := makeTarGz(t, []testEntry{{name: "vault", mode: 0o755, body: "0123456789"}})
	tool, client := serveTool("vault.tar.gz", big)
	if err := installTool("vault", tool, client); err == nil || !strings.Contains(err.Error(), "больше") {
		t.Errorf("обрезанный файл установлен: %v", err)
	}
	if _, err := os.Stat(filepath.Join(toolsBin(), "vault")); !os.IsNotExist(err) {
		t.Errorf("файл установлен: %v", err)
	}
}

// An install interrupted between the two renames of a folder tool leaves the
// old folder aside: the next run puts it back and clears the leftovers.
func TestInterruptedFolderSwapRecovers(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	tool, client := serveTool("x.tar.gz", makeTarGz(t, []testEntry{{name: "bin/x", mode: 0o755, body: "v1"}}))
	tool.Dir, tool.Bin = true, "bin/x"
	if err := installTool("x", tool, client); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(toolsPkg(), "x")
	if err := os.Rename(pkg, filepath.Join(toolsPkg(), ".x.123.old")); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(toolsPkg(), ".x.456.new"), 0o755)
	os.WriteFile(filepath.Join(toolsBin(), ".x.789.download"), []byte("partial"), 0o644)
	missing, client := serveTool("x.tar.gz", nil)
	missing.SHA256 = strings.Repeat("0", 64)
	if err := installTool("x", missing, client); err == nil {
		t.Fatal("ожидалась ошибка sha256")
	}
	if got := readFile(t, filepath.Join(toolsBin(), "x")); got != "v1" {
		t.Errorf("прежняя версия не вернулась: %q", got)
	}
	for _, dir := range []string{toolsPkg(), toolsBin()} {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") {
				t.Errorf("остался %s/%s", dir, e.Name())
			}
		}
	}
}

func captureStdout(t *testing.T, f func() error) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	ferr := f()
	w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	if ferr != nil {
		t.Fatal(ferr)
	}
	return string(out)
}

// Re-adding a folder tool with a new URL keeps it a folder, and box tools
// tells when the config names another release than the installed one.
func TestToolsAddKeepsDirAndListSeesNewRelease(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	v1 := makeTarGz(t, []testEntry{{name: "x/bin/x", mode: 0o755, body: "v1"}, {name: "x/lib/a", mode: 0o644, body: "a"}})
	v2 := makeTarGz(t, []testEntry{{name: "x/bin/x", mode: 0o755, body: "v2"}, {name: "x/lib/a", mode: 0o644, body: "a"}})
	toolServer(t, map[string]string{"/v1/x.tar.gz": string(v1), "/v2/x.tar.gz": string(v2)})
	if err := toolsAdd([]string{"x", "--url", fakeURL + "/v1/x.tar.gz", "--sha256", sha256Of(string(v1)), "--dir", "--bin", "x/bin/x", "--description", "x"}); err != nil {
		t.Fatal(err)
	}
	if err := toolsAdd([]string{"x", "--url", fakeURL + "/v2/x.tar.gz", "--sha256", sha256Of(string(v2)), "--bin", "x/bin/x", "--description", "x"}); err != nil {
		t.Fatal(err)
	}
	if tool, _ := toolEntry(t, "x"); !tool.Dir {
		t.Errorf("dir потерян: %+v", tool)
	}
	if _, err := os.Stat(filepath.Join(toolsPkg(), "x", "x", "lib", "a")); err != nil {
		t.Errorf("файлы рядом с бинарником: %v", err)
	}
	if out := captureStdout(t, toolsList); !strings.Contains(out, "установлен") || strings.Contains(out, "устарел") {
		t.Errorf("box tools:\n%s", out)
	}
	// The config moves on (box.yaml edited by hand) while the old release stays installed.
	data, _ := os.ReadFile(toolsFile())
	os.WriteFile(toolsFile(), bytes.ReplaceAll(data, []byte(sha256Of(string(v2))), []byte(sha256Of(string(v1)))), 0o644)
	if out := captureStdout(t, toolsList); !strings.Contains(out, "устарел") {
		t.Errorf("box tools не видит другую версию:\n%s", out)
	}
}
