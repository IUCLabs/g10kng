package engine

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

type State string

const (
	StateCurrent State = "current"
	StateRetired State = "retired"
)

type Metadata struct {
	Env       string         `yaml:"env"`
	Branch    string         `yaml:"branch"`
	Source    string         `yaml:"source"`
	SHA       string         `yaml:"sha"`
	Slot      int            `yaml:"slot"`
	State     State          `yaml:"state"`
	CreatedAt time.Time      `yaml:"created_at"`
	RetiredAt *time.Time     `yaml:"retired_at,omitempty"`
	Modules   []ModuleRecord `yaml:"modules,omitempty"`
}

var ErrNotSymlink = errors.New("exists and is not a symlink; refusing to replace it")

func slotDir(envDir string, n int) string {
	return filepath.Join(envDir, strconv.Itoa(n))
}

func metaPath(envDir string, n int) string {
	return filepath.Join(envDir, strconv.Itoa(n)+".yaml")
}

// slotNumber parses "N" or "N.yaml"; anything else is not a slot entry.
func slotNumber(name string) (n int, isMeta bool, ok bool) {
	base, isMeta := strings.CutSuffix(name, ".yaml")
	n, err := strconv.Atoi(base)
	if err != nil || n <= 0 || strconv.Itoa(n) != base {
		return 0, false, false
	}
	return n, isMeta, true
}

const lastSlotFile = ".last-slot"

// nextSlot skips every number already used by a slot dir, metadata file or
// an earlier build recorded in .last-slot, so a number is never reused even
// after gc removed the failed slot that held it.
func nextSlot(envDir string) (int, error) {
	entries, err := os.ReadDir(envDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	highest := 0
	data, err := os.ReadFile(filepath.Join(envDir, lastSlotFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return 0, err
	}
	if n, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && n > 0 {
		highest = n
	}
	for _, e := range entries {
		if n, _, ok := slotNumber(e.Name()); ok && n > highest {
			highest = n
		}
	}
	return highest + 1, nil
}

func writeLastSlot(envDir string, n int) error {
	return writeFileAtomic(filepath.Join(envDir, lastSlotFile), []byte(strconv.Itoa(n)+"\n"))
}

func loadMetas(envDir string) (map[int]*Metadata, error) {
	entries, err := os.ReadDir(envDir)
	if errors.Is(err, fs.ErrNotExist) {
		return map[int]*Metadata{}, nil
	}
	if err != nil {
		return nil, err
	}
	metas := map[int]*Metadata{}
	for _, e := range entries {
		n, isMeta, ok := slotNumber(e.Name())
		if !ok || !isMeta {
			continue
		}
		data, err := os.ReadFile(filepath.Join(envDir, e.Name()))
		if err != nil {
			return nil, err
		}
		var m Metadata
		if err := yaml.Unmarshal(data, &m); err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Join(envDir, e.Name()), err)
		}
		m.Slot = n
		metas[n] = &m
	}
	return metas, nil
}

func writeMeta(envDir string, m *Metadata) error {
	data, err := yaml.Marshal(m)
	if err != nil {
		return err
	}
	return writeFileAtomic(metaPath(envDir, m.Slot), data)
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// readCurrent returns the slot the link points at, or 0 when the link is
// missing, dangling, or points outside envDir.
func readCurrent(link, envDir string) (int, string, error) {
	if link == "" {
		return 0, "", nil
	}
	fi, err := os.Lstat(link)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	if fi.Mode()&fs.ModeSymlink == 0 {
		return 0, "", fmt.Errorf("%s %w", link, ErrNotSymlink)
	}
	target, err := os.Readlink(link)
	if err != nil {
		return 0, "", err
	}
	n, isMeta, ok := slotNumber(filepath.Base(target))
	if !ok || isMeta || filepath.Clean(filepath.Dir(target)) != filepath.Clean(envDir) {
		return 0, target, nil
	}
	if fi, err := os.Stat(target); err != nil || !fi.IsDir() {
		return 0, target, nil
	}
	return n, target, nil
}

// swapLink atomically repoints link at target via a temporary symlink renamed
// over it, so readers see either the old or the new slot.
func swapLink(link, target string) error {
	dir := filepath.Dir(link)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if fi, err := os.Lstat(link); err == nil && fi.Mode()&fs.ModeSymlink == 0 {
		return fmt.Errorf("%s %w", link, ErrNotSymlink)
	}
	tmp := filepath.Join(dir, "."+filepath.Base(link)+tmpLinkSuffix)
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(dir)
}
