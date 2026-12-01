package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// Limits of an unpacked tool folder: a small archive must not fill the disk.
// Variables, so that tests can lower them.
var (
	maxUnpacked int64 = 2 << 30
	maxEntries        = 100_000
)

type entryKind int

const (
	entryFile entryKind = iota + 1
	entryDir
	entrySymlink
	entryHardlink
)

// archiveEntry is one entry of a tool archive, whatever the format.
type archiveEntry struct {
	name string
	kind entryKind
	mode fs.FileMode // permission bits as the archive has them
	link string      // target of a symlink or a hard link
	body io.Reader   // content of a file
}

// errStop ends walkArchive early without an error.
var errStop = errors.New("stop")

// walkArchive calls fn for every file, directory and link of the archive f
// (size bytes, the format from config.ToolArchive). Other entries (devices,
// fifos) are skipped.
func walkArchive(f *os.File, size int64, kind string, fn func(archiveEntry) error) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	var err error
	switch kind {
	case "zip":
		err = walkZip(f, size, fn)
	case "tar":
		err = walkTar(f, fn)
	case "tar.gz":
		var gz *gzip.Reader
		if gz, err = gzip.NewReader(f); err == nil {
			err = walkTar(gz, fn)
		}
	case "tar.xz":
		err = walkTarXz(f, fn)
	default:
		return fmt.Errorf("не архив: %q", kind)
	}
	if errors.Is(err, errStop) {
		return nil
	}
	return err
}

func walkTar(r io.Reader, fn func(archiveEntry) error) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		e := archiveEntry{name: hdr.Name, mode: fs.FileMode(hdr.Mode).Perm(), link: hdr.Linkname}
		switch hdr.Typeflag {
		case tar.TypeReg:
			e.kind, e.body = entryFile, tr
		case tar.TypeDir:
			e.kind = entryDir
		case tar.TypeSymlink:
			e.kind = entrySymlink
		case tar.TypeLink:
			e.kind = entryHardlink
		default:
			continue
		}
		if err := fn(e); err != nil {
			return err
		}
	}
}

// unxzCommand is the program that turns a .tar.xz into the plain tar stream it
// holds, on stdout; a variable, so that tests can run either one anywhere.
var unxzCommand = func() []string {
	if runtime.GOOS == "darwin" {
		// The tar of macOS (libarchive) re-packs any archive it reads ("@-").
		return []string{"/usr/bin/tar", "-c", "-f", "-", "--format", "pax", "@-"}
	}
	// GNU tar has no "@-"; xz itself yields the tar inside.
	return []string{"xz", "-d", "-c"}
}

// walkTarXz reads .tar.xz without a new dependency: Go has no xz, so a system
// program decompresses it to a plain tar on stdout, writing nothing to disk;
// every check stays here, in Go.
func walkTarXz(f *os.File, fn func(archiveEntry) error) error {
	var stderr bytes.Buffer
	argv := unxzCommand()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin = f
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		if runtime.GOOS != "darwin" {
			return fmt.Errorf(".tar.xz распаковывает xz: %w (пакет xz-utils или xz)", err)
		}
		return fmt.Errorf(".tar.xz распаковывает /usr/bin/tar из macOS: %w", err)
	}
	err = walkTar(out, fn)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	// The padding after the end of the tar is read too: Wait closes the pipe.
	_, _ = io.Copy(io.Discard, out)
	if werr := cmd.Wait(); werr != nil {
		return fmt.Errorf(".tar.xz: %s: %v: %s", argv[0], werr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func walkZip(f *os.File, size int64, fn func(archiveEntry) error) error {
	zr, err := zip.NewReader(f, size)
	if err != nil {
		return err
	}
	for _, zf := range zr.File {
		m := zf.Mode()
		e := archiveEntry{name: zf.Name, mode: m.Perm()}
		switch {
		case m.IsDir():
			e.kind = entryDir
		case m&fs.ModeSymlink != 0:
			// A zip keeps the target of a symlink as its content.
			target, err := readZip(zf, 4096)
			if err != nil {
				return err
			}
			e.kind, e.link = entrySymlink, string(target)
		case m.IsRegular():
			e.kind = entryFile
		default:
			continue
		}
		if e.kind != entryFile {
			if err := fn(e); err != nil {
				return err
			}
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return err
		}
		e.body = rc
		err = fn(e)
		rc.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func readZip(zf *zip.File, limit int64) ([]byte, error) {
	rc, err := zf.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("%s: слишком длинная ссылка", zf.Name)
	}
	return data, err
}

// maxExtracted bounds the one binary taken out of an archive.
var maxExtracted int64 = 512 << 20

// extractOne copies one file of the archive to out. want is a path inside
// the archive, or a bare name matched against the last element. A bare name
// must point at one file, as in findBin: if several match, the one with the
// executable bit wins, and if that does not decide either, it is an error —
// the first match could be a man page or a completion script of the same name.
func extractOne(f *os.File, size int64, kind, want string, out io.Writer) error {
	entryOf := func(e archiveEntry) (string, bool) {
		p := strings.TrimPrefix(path.Clean(e.name), "./")
		return p, e.kind == entryFile && (p == want || !strings.Contains(want, "/") && path.Base(p) == want)
	}
	var all, exec []string
	err := walkArchive(f, size, kind, func(e archiveEntry) error {
		if p, ok := entryOf(e); ok {
			all = append(all, p)
			if e.mode&0o111 != 0 {
				exec = append(exec, p)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	var pick string
	switch {
	case len(all) == 0:
		return fmt.Errorf("в архиве нет файла %s (укажите --bin)", want)
	case len(all) == 1:
		pick = all[0]
	case len(exec) == 1:
		pick = exec[0]
	default:
		return fmt.Errorf("в архиве несколько файлов %s: %s — укажите --bin", want, strings.Join(all, ", "))
	}
	return walkArchive(f, size, kind, func(e archiveEntry) error {
		if p, ok := entryOf(e); !ok || p != pick {
			return nil
		}
		n, err := io.Copy(out, io.LimitReader(e.body, maxExtracted+1))
		if err != nil {
			return err
		}
		if n > maxExtracted {
			return fmt.Errorf("%s в архиве больше %d МБ — не установлен", pick, maxExtracted>>20)
		}
		return errStop
	})
}

// entryPath checks a path from the archive and cleans it: relative and
// without "..", so that it stays inside the tool folder. "" is the root.
func entryPath(name string) (string, error) {
	if strings.HasPrefix(name, "/") || slices.Contains(strings.Split(name, "/"), "..") {
		return "", fmt.Errorf("в архиве небезопасный путь %q — архив не установлен", name)
	}
	p := path.Clean(name)
	if p == "." {
		return "", nil
	}
	return p, nil
}

// unpackArchive unpacks the whole archive into the empty folder dir.
//
// Only files, directories and relative symlinks that resolve inside dir are
// made. Symlinks of the archive are kept, since node, JVM and other bundles
// rely on them (bin/npm -> ../lib/...), but they are made last and never under
// another symlink: nothing is ever written through one. Then each is resolved
// for real, because a chain of links can leave dir where every single target
// looks harmless. The folder is mounted with the same relative layout in the
// VM, so a link that stays inside here stays inside there.
func unpackArchive(f *os.File, size int64, kind, dir string) error {
	var total int64
	var count int
	type link struct{ name, target string }
	var links []link
	err := walkArchive(f, size, kind, func(e archiveEntry) error {
		if count++; count > maxEntries {
			return fmt.Errorf("в архиве больше %d файлов — архив не установлен", maxEntries)
		}
		p, err := entryPath(e.name)
		if err != nil || p == "" {
			return err
		}
		switch e.kind {
		case entryDir:
			return realDir(dir, p)
		case entrySymlink:
			// Lexically first, for a clear error; for real after all are made.
			to := path.Join(path.Dir(p), e.link)
			if e.link == "" || path.IsAbs(e.link) || to == ".." || strings.HasPrefix(to, "../") {
				return fmt.Errorf("в архиве ссылка %s -> %s ведёт из папки инструмента — архив не установлен", p, e.link)
			}
			links = append(links, link{p, e.link})
			return nil
		case entryHardlink:
			// A hard link repeats a file met earlier: copy it. There are
			// no symlinks yet, so the path cannot lead out of dir.
			src, err := entryPath(e.link)
			if err != nil {
				return err
			}
			fi, err := os.Lstat(filepath.Join(dir, filepath.FromSlash(src)))
			if err != nil || !fi.Mode().IsRegular() {
				return fmt.Errorf("в архиве жёсткая ссылка %s на %q, которого нет раньше", p, e.link)
			}
			in, err := os.Open(filepath.Join(dir, filepath.FromSlash(src)))
			if err != nil {
				return err
			}
			defer in.Close()
			e.body, e.mode = in, fi.Mode().Perm()
		}
		if err := realDir(dir, path.Dir(p)); err != nil {
			return err
		}
		n, err := writeEntry(filepath.Join(dir, filepath.FromSlash(p)), e, maxUnpacked-total)
		total += n
		if err != nil {
			return err
		}
		if total > maxUnpacked {
			return fmt.Errorf("распакованный архив больше %d МБ — архив не установлен", maxUnpacked>>20)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, l := range links {
		if err := realDir(dir, path.Dir(l.name)); err != nil {
			return err
		}
		if err := os.Symlink(l.target, filepath.Join(dir, filepath.FromSlash(l.name))); err != nil {
			return err
		}
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	for _, l := range links {
		real, err := filepath.EvalSymlinks(filepath.Join(dir, filepath.FromSlash(l.name)))
		if err != nil {
			return fmt.Errorf("в архиве ссылка %s -> %s никуда не ведёт — архив не установлен", l.name, l.target)
		}
		if rel, err := filepath.Rel(root, real); err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			return fmt.Errorf("в архиве ссылка %s -> %s ведёт из папки инструмента — архив не установлен", l.name, l.target)
		}
	}
	return nil
}

// writeEntry writes a file of the archive, at most limit+1 bytes. Only the
// executable bit is taken from the archive: no setuid, no world-writable.
func writeEntry(dst string, e archiveEntry, limit int64) (int64, error) {
	mode := fs.FileMode(0o644)
	if e.mode&0o111 != 0 {
		mode = 0o755
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(out, io.LimitReader(e.body, limit+1))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		// Chmod, not the umask: the VM user is not the owner of the files.
		err = os.Chmod(dst, mode)
	}
	return n, err
}

// realDir makes the directory rel inside dir, one element at a time, and
// refuses an element that is a symlink or a file: what is written there must
// land inside dir.
func realDir(dir, rel string) error {
	cur := dir
	for _, elem := range strings.Split(rel, "/") {
		if elem == "." || elem == "" {
			continue
		}
		cur = filepath.Join(cur, elem)
		fi, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(cur, 0o755); err != nil {
				return err
			}
			if err := os.Chmod(cur, 0o755); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("в архиве %s — не папка, а в неё пишется — архив не установлен", rel)
		}
	}
	return nil
}

// findBin finds the command of a tool folder. want is a path inside the
// archive, or a bare name: then the only file with that name anywhere.
func findBin(dir, want string) (string, error) {
	p, err := entryPath(want)
	if err != nil || p == "" {
		return "", fmt.Errorf("--bin: путь внутри архива: %q", want)
	}
	if fi, err := os.Lstat(filepath.Join(dir, p)); strings.Contains(p, "/") || err == nil && !fi.IsDir() {
		return p, checkExecutable(dir, p)
	}
	var found []string
	err = filepath.WalkDir(dir, func(fpath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == p {
			rel, err := filepath.Rel(dir, fpath)
			if err != nil {
				return err
			}
			found = append(found, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	switch len(found) {
	case 0:
		return "", fmt.Errorf("в архиве нет файла %s (укажите --bin)", want)
	case 1:
		return found[0], checkExecutable(dir, found[0])
	}
	return "", fmt.Errorf("в архиве несколько файлов %s: %s — укажите --bin", want, strings.Join(found, ", "))
}

func checkExecutable(dir, p string) error {
	fi, err := os.Stat(filepath.Join(dir, filepath.FromSlash(p)))
	if err != nil {
		return fmt.Errorf("в архиве нет файла %s (укажите --bin)", p)
	}
	if !fi.Mode().IsRegular() || fi.Mode()&0o111 == 0 {
		return fmt.Errorf("в архиве %s — не исполняемый файл", p)
	}
	return nil
}
