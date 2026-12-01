package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	catalogfs "box/catalog"
	"box/internal/config"
)

// A company catalog lives outside the binary: box reads it over the embedded
// catalog/, so services and roles that are specific to a company ship as data,
// in a repository of their own, without a fork of box.
//
//	~/.config/box/catalog/company.yaml          dns, corp_ca_domain, common config
//	~/.config/box/catalog/services/<name>.yaml  GitLab, Jira: host, token, rules
//	~/.config/box/catalog/roles/<name>.yaml     a role: its agents and services
//
// A file of the catalog replaces the file of the same name in the embedded one,
// so a company catalog may as well add four services and two roles and keep
// nothing else. BOX_CATALOG points box at another directory (tests, CI).

// catalogSourceName is the file of the catalog directory that records where
// box catalog source cloned it from.
const catalogSourceName = ".source"

// catalogDir is the catalog of the company: ~/.config/box/catalog.
func catalogDir() string {
	if dir := os.Getenv("BOX_CATALOG"); dir != "" {
		return dir
	}
	return filepath.Join(config.Dir(), "catalog")
}

// catalogSource is what box catalog source cloned: a URL or a directory.
func catalogSource() (string, error) {
	data, err := os.ReadFile(filepath.Join(catalogDir(), catalogSourceName))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// catalogCommit is the commit of the catalog, as box profile shows it: a
// catalog edited by hand has none.
func catalogCommit() string {
	out, err := exec.Command("git", "-C", catalogDir(), "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// catalogLayers is the embedded catalog and, when there is one, the company's
// catalog over it.
func catalogLayers() ([]fs.FS, error) {
	dir := catalogDir()
	fi, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return []fs.FS{catalogfs.FS}, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("каталог %s — не папка: box catalog source <URL>", dir)
	}
	return []fs.FS{catalogfs.FS, os.DirFS(dir)}, nil
}

// activeCatalog is what box setup and box catalog offer: the embedded catalog
// with the company's catalog over it.
func activeCatalog() (*catalog, error) {
	layers, err := catalogLayers()
	if err != nil {
		return nil, err
	}
	return readCatalogLayers(layers...)
}

// catalogOrigin is where the catalog comes from, as box catalog and box profile
// say it: the embedded one alone, or the company's over it.
func catalogOrigin() string {
	dir := catalogDir()
	if _, err := os.Stat(dir); err != nil {
		return "встроенный"
	}
	if src, err := catalogSource(); err == nil {
		if commit := catalogCommit(); commit != "" {
			return src + "@" + commit
		}
		return src
	}
	return dir
}

func catalogCommand(args []string) error {
	if len(args) == 0 {
		return catalogShow()
	}
	if args[0] == "--check" {
		if len(args) != 2 {
			return errors.New("использование: box catalog --check <папка>")
		}
		return catalogCheck(args[1])
	}
	switch args[0] {
	case "source":
		if len(args) != 2 {
			return errors.New("использование: box catalog source <URL git-репозитория или папка>")
		}
		return catalogSourceSet(args[1])
	case "update":
		if len(args) != 1 {
			return errors.New("использование: box catalog update")
		}
		return catalogUpdate()
	case "none":
		if len(args) != 1 {
			return errors.New("использование: box catalog none")
		}
		return catalogRemove()
	}
	return fmt.Errorf("box catalog: %q (есть: source <URL>, update, none, --check <папка>)", args[0])
}

// catalogCheck validates a catalog directory over the embedded one the way box
// would read it: the gate for a company catalog in its own CI.
func catalogCheck(dir string) error {
	data, err := readCatalogLayers(catalogfs.FS, os.DirFS(dir))
	if err != nil {
		return err
	}
	fmt.Printf("каталог в порядке: %d сервисов (вместе со встроенными), %d ролей: %s\n",
		len(data.services), len(data.roles), strings.Join(catalogRoleNames(data), ", "))
	return nil
}

func catalogRoleNames(c *catalog) []string {
	var names []string
	for _, r := range c.roles {
		names = append(names, r.name)
	}
	return names
}

// catalogSourceSet clones a company catalog over the embedded one. It is
// validated before anything is written: a broken catalog would break box setup
// and every box catalog.
func catalogSourceSet(src string) error {
	if _, err := os.Stat(catalogDir()); err == nil {
		return fmt.Errorf("каталог уже есть: %s (обновить — box catalog update, убрать — box catalog none)", catalogDir())
	}
	if strings.HasPrefix(src, "-") {
		return fmt.Errorf("box catalog: %q — не URL и не папка", src)
	}
	tmp := catalogDir() + ".tmp"
	os.RemoveAll(tmp)
	if err := git("", "clone", "--depth", "1", src, tmp); err != nil {
		os.RemoveAll(tmp)
		return fmt.Errorf("каталог не склонирован: %w", err)
	}
	os.RemoveAll(filepath.Join(tmp, ".git-does-not-exist"))
	if _, err := readCatalogLayers(catalogfs.FS, os.DirFS(tmp)); err != nil {
		os.RemoveAll(tmp)
		return fmt.Errorf("каталог не принят: %w", err)
	}
	if err := os.RemoveAll(filepath.Join(tmp, catalogSourceName)); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, catalogSourceName), []byte(src+"\n"), 0o644); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if err := os.MkdirAll(config.Dir(), 0o755); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if err := os.Rename(tmp, catalogDir()); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	fmt.Printf("каталог: %s\nпрофили: box setup, посмотреть — box profile\n", catalogOrigin())
	return nil
}

// catalogUpdate brings the catalog up to its upstream, the same way box upgrade
// does with the box clone.
func catalogUpdate() error {
	dir := catalogDir()
	if _, err := os.Stat(dir); err != nil {
		return errors.New("каталога нет: box catalog source <URL>")
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return fmt.Errorf("каталог %s правится руками: обновлять нечего", dir)
	}
	before := catalogCommit()
	if err := git(dir, "pull", "--ff-only"); err != nil {
		return err
	}
	after := catalogCommit()
	if before == after {
		fmt.Printf("каталог не изменился: %s\n", after)
		return nil
	}
	fmt.Printf("каталог обновлён: %s → %s\n", before, after)
	if _, err := readCatalogLayers(catalogfs.FS, os.DirFS(dir)); err != nil {
		return fmt.Errorf("новый каталог не принят: %w (брать профиль заново не нужно: он уже записан)", err)
	}
	return nil
}

// catalogRemove goes back to the embedded catalog. The profile installed stays:
// it is a file of its own, and box does not read the catalog to run.
func catalogRemove() error {
	dir := catalogDir()
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		fmt.Println("каталога компании нет: только встроенный")
		return nil
	}
	if src, err := catalogSource(); err == nil {
		fmt.Printf("убираю %s (%s)\n", dir, src)
	} else {
		fmt.Printf("убираю %s\n", dir)
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	fmt.Println("каталог: встроенный (вернуть — box catalog source <URL>)")
	return nil
}

// git runs git, in dir unless it is empty. The output goes to stderr: the
// command prints what it did itself.
func git(dir string, args ...string) error {
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return nil
}
