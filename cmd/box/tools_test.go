package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"box/internal/config"
)

// toolServer makes toolsClient serve binaries by path under fakeURL; tools
// must come over https.
func toolServer(t *testing.T, files map[string]string) {
	old := toolsClient
	toolsClient = fakeHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(func() { toolsClient = old })
}

func sha256Of(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func toolEntry(t *testing.T, name string) (config.Tool, bool) {
	t.Helper()
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	tool, ok := cfg.Tools[name]
	return tool, ok
}

// A failed update keeps the old entry: the old binary stays in the VM and the
// agent must still know what it is.
func TestToolsAddFailedUpdateKeepsOld(t *testing.T) {
	cases := map[string]struct{ path, sha string }{
		"неверный sha256": {"/v2", sha256Of("другой файл")},
		"404":             {"/missing", sha256Of("v2")},
	}
	for what, c := range cases {
		t.Run(what, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			toolServer(t, map[string]string{"/v1": "v1", "/v2": "v2"})
			if err := toolsAdd([]string{"jq", "--url", fakeURL + "/v1", "--sha256", sha256Of("v1"), "--description", "старый jq"}); err != nil {
				t.Fatal(err)
			}
			if err := toolsAdd([]string{"jq", "--url", fakeURL + c.path, "--sha256", c.sha, "--description", "новый jq"}); err == nil {
				t.Fatal("ожидалась ошибка")
			}
			tool, ok := toolEntry(t, "jq")
			if !ok || tool.URL != fakeURL+"/v1" || tool.SHA256 != sha256Of("v1") || tool.Description != "старый jq" {
				t.Errorf("запись: %v %+v", ok, tool)
			}
			if data, err := os.ReadFile(filepath.Join(toolsBin(), "jq")); err != nil || string(data) != "v1" {
				t.Errorf("бинарник: %q %v", data, err)
			}
			if entries, _ := os.ReadDir(toolsBin()); len(entries) != 1 {
				t.Errorf("в %s лишние файлы: %v", toolsBin(), entries)
			}
		})
	}
}

func TestToolsAddFailedFirstInstall(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	toolServer(t, map[string]string{"/v1": "v1"})
	if err := toolsAdd([]string{"jq", "--url", fakeURL + "/v1", "--sha256", sha256Of("другой файл"), "--description", "jq"}); err == nil {
		t.Fatal("ожидалась ошибка")
	}
	if tool, ok := toolEntry(t, "jq"); ok {
		t.Errorf("осталась запись: %+v", tool)
	}
	if _, err := os.Stat(toolsFile()); !os.IsNotExist(err) {
		t.Errorf("%s создан: %v", toolsFile(), err)
	}
	if _, err := os.Stat(filepath.Join(toolsBin(), "jq")); !os.IsNotExist(err) {
		t.Errorf("бинарник установлен: %v", err)
	}
}

// The config is still checked before the download.
func TestToolsAddBadConfigNoDownload(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var downloads atomic.Int32
	old := toolsClient
	toolsClient = fakeHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { downloads.Add(1) }))
	defer func() { toolsClient = old }()
	if err := toolsAdd([]string{"jq", "--url", fakeURL + "/v1", "--sha256", "nope", "--description", "jq"}); err == nil {
		t.Fatal("ожидалась ошибка")
	}
	if err := toolsAdd([]string{"jq", "--url", fakeURL + "/v1", "--sha256", sha256Of("v1"), "--description", "jq", "--service", "nope"}); err == nil {
		t.Fatal("ожидалась ошибка")
	}
	if n := downloads.Load(); n != 0 {
		t.Errorf("скачиваний: %d", n)
	}
}

// box tools rm jq must not touch tools.yaml with only jql in it.
func TestToolsRemoveBySubstring(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	content := "tools:\n    jql: {url: 'https://example.org/jql', sha256: " + sha256Of("jql") + ", description: jql}\n"
	if err := os.MkdirAll(filepath.Dir(toolsFile()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(toolsFile(), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := toolsRemove("jq"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(toolsFile()); err != nil || string(data) != content {
		t.Errorf("%s изменён: %q %v", toolsFile(), data, err)
	}
	if err := toolsRemove("jql"); err != nil {
		t.Fatal(err)
	}
	if tool, ok := toolEntry(t, "jql"); ok {
		t.Errorf("jql не убран: %+v", tool)
	}
}

// testEntry is one entry of a test archive: a file with body, a directory
// (name ends with /), or a symlink (link is set).
type testEntry struct {
	name string
	mode fs.FileMode
	body string
	link string
	hard bool // link is a hard link (tar only)
}

func makeTar(t *testing.T, entries []testEntry) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Mode: int64(e.mode), Typeflag: tar.TypeReg, Size: int64(len(e.body))}
		switch {
		case e.hard:
			hdr.Typeflag, hdr.Linkname, hdr.Size = tar.TypeLink, e.link, 0
		case e.link != "":
			hdr.Typeflag, hdr.Linkname, hdr.Size = tar.TypeSymlink, e.link, 0
		case strings.HasSuffix(e.name, "/"):
			hdr.Typeflag, hdr.Size = tar.TypeDir, 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Size > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTarGz(t *testing.T, entries []testEntry) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(makeTar(t, entries)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeZip(t *testing.T, entries []testEntry) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		body := e.body
		switch {
		case e.link != "":
			hdr.SetMode(fs.ModeSymlink | 0o777)
			body = e.link
		case strings.HasSuffix(e.name, "/"):
			hdr.SetMode(fs.ModeDir | 0o755)
		default:
			hdr.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// makeTarXz packs with the tar of macOS, the one that unpacks .tar.xz.
func makeTarXz(t *testing.T, entries []testEntry) []byte {
	if out, err := exec.Command("/usr/bin/tar", "--version").Output(); err != nil || !strings.Contains(string(out), "bsdtar") {
		t.Skip("нет bsdtar в /usr/bin/tar")
	}
	dir := t.TempDir()
	plain, xz := filepath.Join(dir, "a.tar"), filepath.Join(dir, "a.tar.xz")
	if err := os.WriteFile(plain, makeTar(t, entries), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/usr/bin/tar", "-c", "-J", "-f", xz, "@"+plain).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	data, err := os.ReadFile(xz)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// serveTool returns the tool entry for data, sha256 included, and a client
// that serves it.
func serveTool(file string, data []byte) (config.Tool, *http.Client) {
	client := fakeHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(data) }))
	sum := sha256.Sum256(data)
	return config.Tool{URL: fakeURL + "/" + file, SHA256: hex.EncodeToString(sum[:])}, client
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestInstallToolBinaryFromArchive(t *testing.T) {
	entries := []testEntry{
		{name: "vault_1.0/README", mode: 0o644, body: "readme"},
		{name: "vault_1.0/vault", mode: 0o755, body: "#!/bin/sh\necho vault\n"},
	}
	for _, c := range []struct {
		file string
		data []byte
	}{
		{"vault.zip", makeZip(t, entries)},
		{"vault.tar.gz", makeTarGz(t, entries)},
		{"vault.tgz?download=1", makeTarGz(t, entries)},
		{"vault", []byte("#!/bin/sh\necho vault\n")},
	} {
		t.Run(c.file, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			tool, client := serveTool(c.file, c.data)
			if err := installTool("vault", tool, client); err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(toolsBin(), "vault")
			fi, err := os.Lstat(bin)
			if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o755 {
				t.Fatalf("%v %v", fi, err)
			}
			if got := readFile(t, bin); got != "#!/bin/sh\necho vault\n" {
				t.Errorf("%q", got)
			}
			if _, err := os.Stat(toolsPkg()); !os.IsNotExist(err) {
				t.Errorf("без --dir папка pkg не нужна: %v", err)
			}
		})
	}
}

func TestToolArchiveUnsupported(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	tool, client := serveTool("x.tar.bz2", []byte("x"))
	err := installTool("x", tool, client)
	if err == nil || !strings.Contains(err.Error(), "не поддерживается") {
		t.Fatalf("%v", err)
	}
}

// dirEntries is a tool like aws-cli: the command beside its libraries, with
// a symlink inside the folder.
var dirEntries = []testEntry{
	{name: "./", mode: 0o755},
	{name: "aws/", mode: 0o755},
	{name: "aws/dist/", mode: 0o700},
	{name: "aws/dist/aws", mode: 0o4755, body: "#!/bin/sh\necho aws\n"},
	{name: "aws/dist/lib/libpython.so", mode: 0o666, body: "lib"},
	{name: "aws/dist/lib/data/models.json", mode: 0o644, body: "{}"},
	{name: "aws/install", mode: 0o755, body: "#!/bin/sh\n"},
	{name: "aws/dist/aws_completer", link: "aws"},
	{name: "aws/lib", link: "dist/lib"},
}

func TestInstallToolDir(t *testing.T) {
	for _, c := range []struct {
		file string
		make func(*testing.T, []testEntry) []byte
	}{
		{"aws.tar.gz", makeTarGz},
		{"aws.zip", makeZip},
		{"aws.tar.xz", makeTarXz},
	} {
		t.Run(c.file, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			tool, client := serveTool(c.file, c.make(t, dirEntries))
			tool.Dir, tool.Bin = true, "aws/dist/aws"
			if err := installTool("aws", tool, client); err != nil {
				t.Fatal(err)
			}
			bin := filepath.Join(toolsBin(), "aws")
			if target, err := os.Readlink(bin); err != nil || target != "../pkg/aws/aws/dist/aws" {
				t.Fatalf("ссылка bin/aws: %q %v", target, err)
			}
			if got := readFile(t, bin); got != "#!/bin/sh\necho aws\n" {
				t.Errorf("%q", got)
			}
			pkg := filepath.Join(toolsPkg(), "aws")
			for p, want := range map[string]fs.FileMode{
				"":                          fs.ModeDir | 0o755,
				"aws/dist":                  fs.ModeDir | 0o755,
				"aws/dist/aws":              0o755, // no setuid
				"aws/dist/lib/libpython.so": 0o644, // not world-writable
				"aws/install":               0o755,
				"aws/dist/aws_completer":    fs.ModeSymlink | 0o755,
			} {
				fi, err := os.Lstat(filepath.Join(pkg, p))
				if err != nil {
					t.Errorf("%s: %v", p, err)
					continue
				}
				got := fi.Mode() & (fs.ModeType | fs.ModePerm | fs.ModeSetuid)
				if got.Type() == fs.ModeSymlink {
					got = fs.ModeSymlink | 0o755
				}
				if got != want {
					t.Errorf("%s: %v, ожидалось %v", p, got, want)
				}
			}
			if got := readFile(t, filepath.Join(pkg, "aws/lib/data/models.json")); got != "{}" {
				t.Errorf("ссылка на папку внутри архива: %q", got)
			}
			if entries, _ := os.ReadDir(toolsPkg()); len(entries) != 1 {
				t.Errorf("в pkg лишнее: %v", entries)
			}
		})
	}
}

func TestInstallToolDirFindsBinByName(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	tool, client := serveTool("aws.zip", makeZip(t, dirEntries))
	tool.Dir = true // bin: the only file named aws
	if err := installTool("aws", tool, client); err != nil {
		t.Fatal(err)
	}
	if target, _ := os.Readlink(filepath.Join(toolsBin(), "aws")); target != "../pkg/aws/aws/dist/aws" {
		t.Errorf("%q", target)
	}
}

func TestInstallToolDirRejects(t *testing.T) {
	ok := testEntry{name: "x", mode: 0o755, body: "#!/bin/sh\n"}
	cases := map[string]struct {
		entries []testEntry
		bin     string
		err     string
	}{
		"../evil":                {[]testEntry{ok, {name: "../evil", mode: 0o755, body: "evil"}}, "", "небезопасный путь"},
		"a/../../evil":           {[]testEntry{ok, {name: "a/../../evil", mode: 0o644, body: "evil"}}, "", "небезопасный путь"},
		"абсолютный путь":        {[]testEntry{ok, {name: "/tmp/evil", mode: 0o644, body: "evil"}}, "", "небезопасный путь"},
		"ссылка наружу":          {[]testEntry{ok, {name: "out", link: "../../evil"}}, "", "ведёт из папки"},
		"ссылка по абсолютному":  {[]testEntry{ok, {name: "passwd", link: "/etc/passwd"}}, "", "ведёт из папки"},
		"запись через ссылку":    {[]testEntry{ok, {name: "d", link: "."}, {name: "d/e", link: "../evil"}}, "", "не папка"},
		"цепочка ссылок наружу":  {[]testEntry{ok, {name: "sub/", mode: 0o755}, {name: "d", link: "sub/.."}, {name: "e", link: "d/../evil"}}, "", "никуда не ведёт"},
		"bin — ссылка наружу":    {[]testEntry{{name: "x", link: "../../bin/sh"}}, "", "ведёт из папки"},
		"нет bin":                {[]testEntry{{name: "y", mode: 0o755, body: "y"}}, "", "нет файла x"},
		"bin не исполняемый":     {[]testEntry{{name: "x", mode: 0o644, body: "x"}}, "", "не исполняемый"},
		"bin — папка":            {[]testEntry{{name: "x/", mode: 0o755}}, "", "нет файла x"},
		"два файла с именем bin": {[]testEntry{{name: "a/x", mode: 0o755, body: "a"}, {name: "b/x", mode: 0o755, body: "b"}}, "", "несколько файлов"},
		"bin с .. в пути":        {[]testEntry{ok}, "../x", "--bin"},
		"бомба по размеру":       {[]testEntry{ok, {name: "zeros", mode: 0o644, body: strings.Repeat("\x00", 2<<20)}}, "", "больше 1 МБ"},
		"бомба по числу файлов":  {append([]testEntry{ok}, manyFiles(20)...), "", "больше 10 файлов"},
		"файл, а в него — папка": {[]testEntry{ok, {name: "f", mode: 0o644, body: "f"}, {name: "f/g", mode: 0o644, body: "g"}}, "", "не папка"},
	}
	defer func(size int64, n int) { maxUnpacked, maxEntries = size, n }(maxUnpacked, maxEntries)
	maxUnpacked, maxEntries = 1<<20, 10
	for what, c := range cases {
		for _, format := range []struct {
			file string
			make func(*testing.T, []testEntry) []byte
		}{{"x.tar.gz", makeTarGz}, {"x.zip", makeZip}} {
			t.Run(what+"/"+format.file, func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("HOME", home)
				tool, client := serveTool(format.file, format.make(t, c.entries))
				tool.Dir, tool.Bin = true, c.bin
				err := installTool("x", tool, client)
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("ожидалась ошибка «%s», получено %v", c.err, err)
				}
				if _, err := os.Lstat(filepath.Join(toolsBin(), "x")); !os.IsNotExist(err) {
					t.Errorf("bin/x появился: %v", err)
				}
				if entries, _ := os.ReadDir(toolsPkg()); len(entries) != 0 {
					t.Errorf("в pkg осталось: %v", entries)
				}
				if entries, _ := os.ReadDir(toolsBin()); len(entries) != 0 {
					t.Errorf("в bin осталось: %v", entries)
				}
				for _, p := range []string{"evil", ".box/evil", ".box/tools/evil", ".box/tools/pkg/evil"} {
					if _, err := os.Lstat(filepath.Join(home, p)); err == nil {
						t.Errorf("записано снаружи: %s", p)
					}
				}
			})
		}
	}
}

func manyFiles(n int) []testEntry {
	var out []testEntry
	for i := range n {
		out = append(out, testEntry{name: "f/" + strings.Repeat("a", i+1), mode: 0o644})
	}
	return out
}

// A hard link of a tar becomes a copy of the file it repeats.
func TestInstallToolDirHardLink(t *testing.T) {
	for what, c := range map[string]struct {
		link string
		err  string
	}{
		"копия":      {"bin/x", ""},
		"наружу":     {"../../bin/sh", "небезопасный путь"},
		"на будущий": {"bin/later", "которого нет раньше"},
	} {
		t.Run(what, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			tool, client := serveTool("x.tar.gz", makeTarGz(t, []testEntry{
				{name: "bin/x", mode: 0o755, body: "x"},
				{name: "bin/x2", link: c.link, hard: true},
				{name: "bin/later", mode: 0o644, body: "later"},
			}))
			tool.Dir, tool.Bin = true, "bin/x2"
			err := installTool("x", tool, client)
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("ожидалась ошибка «%s», получено %v", c.err, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, filepath.Join(toolsBin(), "x")); got != "x" {
				t.Errorf("%q", got)
			}
		})
	}
}

// The sha256 is checked before anything is unpacked.
func TestInstallToolDirChecksSHA256First(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	tool, client := serveTool("x.zip", makeZip(t, dirEntries))
	tool.Dir, tool.SHA256 = true, strings.Repeat("0", 64)
	if err := installTool("aws", tool, client); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatal(err)
	}
	if _, err := os.Stat(toolsPkg()); !os.IsNotExist(err) {
		t.Errorf("pkg создан до проверки sha256: %v", err)
	}
}

func TestInstallToolDirReplacesVersion(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	v1, client := serveTool("x.tar.gz", makeTarGz(t, []testEntry{
		{name: "bin/x", mode: 0o755, body: "v1"}, {name: "lib/old.so", mode: 0o644, body: "old"},
	}))
	v1.Dir, v1.Bin = true, "bin/x"
	if err := installTool("x", v1, client); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(toolsBin(), "x")
	pkg := filepath.Join(toolsPkg(), "x")

	// A broken version does not touch the installed one.
	bad, client := serveTool("x.zip", makeZip(t, []testEntry{{name: "bin/y", mode: 0o755, body: "v2"}}))
	bad.Dir, bad.Bin = true, "bin/x"
	if err := installTool("x", bad, client); err == nil {
		t.Fatal("ожидалась ошибка")
	}
	if got := readFile(t, bin); got != "v1" {
		t.Fatalf("после неудачи: %q", got)
	}

	v2, client := serveTool("x.zip", makeZip(t, []testEntry{{name: "x-2/x", mode: 0o755, body: "v2"}}))
	v2.Dir, v2.Bin = true, "x-2/x"
	if err := installTool("x", v2, client); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, bin); got != "v2" {
		t.Errorf("%q", got)
	}
	if _, err := os.Stat(filepath.Join(pkg, "lib/old.so")); !os.IsNotExist(err) {
		t.Errorf("файл прежней версии остался: %v", err)
	}
	if entries, _ := os.ReadDir(toolsPkg()); len(entries) != 1 {
		t.Errorf("в pkg лишнее: %v", entries)
	}

	// Back to a single binary: the folder goes.
	v3, client := serveTool("x", []byte("v3"))
	if err := installTool("x", v3, client); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(bin); err != nil || !fi.Mode().IsRegular() || readFile(t, bin) != "v3" {
		t.Errorf("bin/x: %v %v", fi, err)
	}
	if _, err := os.Stat(pkg); !os.IsNotExist(err) {
		t.Errorf("pkg/x остался: %v", err)
	}
}

func TestToolsRemoveDir(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	tool, client := serveTool("aws.zip", makeZip(t, dirEntries))
	tool.Dir, tool.Bin = true, "aws/dist/aws"
	if err := installTool("aws", tool, client); err != nil {
		t.Fatal(err)
	}
	if err := toolsRemove("aws"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(toolsBin(), "aws"), filepath.Join(toolsPkg(), "aws")} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s остался: %v", p, err)
		}
	}
}

// A failed update keeps both the installed version and its entry.
func TestToolsAddFailedUpdateKeepsEntry(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	data := []byte("v1")
	defer func(c *http.Client) { toolsClient = c }(toolsClient)
	toolsClient = fakeHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(data) }))
	sum := sha256.Sum256(data)
	add := func(sha string) error {
		return toolsAdd([]string{"x", "--url", fakeURL + "/x", "--sha256", sha, "--description", "x"})
	}
	if err := add(hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}
	if err := add(strings.Repeat("0", 64)); err == nil {
		t.Fatal("ожидалась ошибка sha256")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Tools["x"].SHA256; got != hex.EncodeToString(sum[:]) {
		t.Errorf("запись о прежней версии: %q", got)
	}
	if got := readFile(t, filepath.Join(toolsBin(), "x")); got != "v1" {
		t.Errorf("%q", got)
	}
}
