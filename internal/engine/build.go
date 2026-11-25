package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/IUCLabs/g10kng/internal/config"
	"golang.org/x/sys/unix"
)

// Build describes a slot under construction. Steps run after the checkout and
// before metadata is written; any error abandons the slot.
type Build struct {
	Env     string
	Branch  string
	Source  string
	SHA     string
	Slot    int
	Dir     string
	SeedDir string
	// Seed marks a build of the pristine seed slot, which hooks never touch.
	Seed bool
	// Modules is the slot's Puppetfile resolution, recorded in its metadata.
	Modules []ModuleRecord
}

// BuildStep runs inside a slot whose files may be hardlinks shared with the
// seed and sibling slots: a step must unlink and create a file to change it,
// never write to an existing path in place.
type BuildStep func(ctx context.Context, b *Build) error

func (e *Engine) build(ctx context.Context, c *cache, b *Build) error {
	if err := c.addWorktree(ctx, b.Dir, b.SHA); err != nil {
		return err
	}
	if b.SeedDir != "" && e.cfg.G10kng.SeedMode != config.SeedModeCheckout {
		skip, err := e.seedStoreLinks(b)
		if err != nil {
			return fmt.Errorf("read seed modules: %w", err)
		}
		if err := linkTree(ctx, b.SeedDir, b.Dir, e.fileSem, e.link, skip); err != nil {
			return fmt.Errorf("hardlink from seed: %w", err)
		}
		if err := copySeedIndex(b.SeedDir, b.Dir); err != nil {
			return fmt.Errorf("copy seed index: %w", err)
		}
	}
	// With the seed's stat-clean index in place, --reset -u rewrites only the
	// paths that differ; git unlinks each one and creates it O_EXCL, so the
	// inodes shared with the seed are never written.
	if _, err := runGit(ctx, b.Dir, "read-tree", "--reset", "-u", "HEAD"); err != nil {
		return err
	}
	for _, step := range e.steps {
		if err := step(ctx, b); err != nil {
			return err
		}
	}
	return nil
}

func copySeedIndex(seedDir, dstDir string) error {
	src, err := worktreeGitDir(seedDir)
	if err != nil {
		return err
	}
	dst, err := worktreeGitDir(dstDir)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(src, "index"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dst, "index"), data, 0o644)
}

// seedStoreLinks returns the seed's module store links, which a slot never
// copies: their relative targets only resolve at the seed's depth, and the
// module step links every store module itself.
func (e *Engine) seedStoreLinks(b *Build) (map[string]bool, error) {
	if !e.modules {
		return nil, nil
	}
	seed, err := e.seedModules(b)
	if err != nil {
		return nil, err
	}
	skip := map[string]bool{}
	for p, r := range seed {
		if r.Store != "" {
			skip[filepath.FromSlash(p)] = true
		}
	}
	return skip, nil
}

// linkTree hardlinks every file under src (except its top-level .git and the
// paths in skip) into dst. Directories are created fresh so each slot owns
// its own dirents. sem bounds file operations across every concurrent
// linkTree of a deploy.
func linkTree(ctx context.Context, src, dst string, sem chan struct{}, link func(string, string) error, skip map[string]bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		once     sync.Once
		firstErr error
	)
	fail := func(err error) {
		once.Do(func() { firstErr = err; cancel() })
	}
	type dirMode struct {
		path string
		mode fs.FileMode
	}
	var dirs []dirMode
	walkErr := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if rel == ".git" || skip[rel] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			if err := os.Mkdir(target, 0o700); err != nil {
				return err
			}
			dirs = append(dirs, dirMode{target, info.Mode() & (fs.ModePerm | fs.ModeSetgid | fs.ModeSticky)})
			return nil
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		wg.Go(func() {
			defer func() { <-sem }()
			if err := linkFile(link, p, target); err != nil {
				fail(err)
			}
		})
		return nil
	})
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	if walkErr != nil {
		return walkErr
	}
	for _, d := range dirs {
		if err := os.Chmod(d.path, d.mode); err != nil {
			return err
		}
	}
	return nil
}

func linkFile(link func(string, string) error, src, dst string) error {
	err := link(src, dst)
	if errors.Is(err, syscall.EMLINK) {
		return copyFile(src, dst)
	}
	return err
}

func copyFile(src, dst string) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		return os.Symlink(target, dst)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// syncFS flushes the filesystem holding dir, so every file of a freshly built
// slot is durable before metadata and the link make it visible.
func syncFS(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return unix.Syncfs(int(f.Fd()))
}
