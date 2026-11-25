package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/IUCLabs/g10kng/internal/config"
	"github.com/IUCLabs/g10kng/internal/forge"
	"github.com/IUCLabs/g10kng/internal/puppetfile"
)

const (
	storeDirName   = ".modules"
	storeTmpPrefix = ".tmp-"
)

func (e *Engine) storeMode() bool { return e.cfg.G10kng.ModuleMode != config.ModuleModeInline }

func (e *Engine) storeDir() string { return filepath.Join(e.dataDir(), storeDirName) }

func (e *Engine) storeEntry(key string) string {
	return filepath.Join(e.storeDir(), filepath.FromSlash(key))
}

// storeKey names the store entry holding exactly the content rec resolves to:
// "<name>/<type>-<hash>-<sha or version>", the hash covering every field that
// identifies the content and the suffix only there for humans.
func storeKey(rec ModuleRecord) string {
	h := sha256.Sum256([]byte(strings.Join([]string{rec.Type, rec.Source, rec.Name, rec.SHA, rec.Version}, "\x00")))
	readable := rec.Version
	if rec.Type == ModuleGit {
		readable = rec.SHA[:min(len(rec.SHA), 12)]
	}
	return config.SanitizeEnvName(rec.Name) + "/" + rec.Type + "-" + hex.EncodeToString(h[:8]) + "-" + config.SanitizeEnvName(readable)
}

// ensureEntry returns the store entry for rec, building it at most once per
// run however many environments need it.
func (e *Engine) ensureEntry(m puppetfile.Module, rec ModuleRecord) (string, error) {
	return e.memo.do("store\x00"+rec.Store, func() (string, error) {
		return e.buildEntry(e.runCtx, rec.Store, func(ctx context.Context, dst string) error {
			return e.fillModule(ctx, m, rec, dst)
		})
	})
}

func (e *Engine) fillModule(ctx context.Context, m puppetfile.Module, rec ModuleRecord, dst string) error {
	if rec.Type == ModuleGit {
		return e.cacheFor(m.Git).export(ctx, rec.SHA, dst)
	}
	client := e.forgeClient()
	tarball, err := e.memo.do("tarball\x00"+rec.Name+"\x00"+rec.Version, func() (string, error) {
		return client.Tarball(e.runCtx, rec.Name, rec.Version)
	})
	if err != nil {
		return err
	}
	return forge.Extract(tarball, dst)
}

// buildEntry fills a temp dir beside the entry, makes it durable and
// read-only, then renames it into place. An entry that already exists, or
// appears while building, is reused and the temp discarded.
func (e *Engine) buildEntry(ctx context.Context, key string, fill func(context.Context, string) error) (string, error) {
	final := e.storeEntry(key)
	if fi, err := os.Lstat(final); err == nil {
		if !fi.IsDir() {
			return "", fmt.Errorf("store entry %s is not a directory", final)
		}
		return final, nil
	}
	parent := filepath.Dir(final)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(parent, storeTmpPrefix+filepath.Base(final)+"-")
	if err != nil {
		return "", err
	}
	placed := false
	defer func() {
		if !placed {
			_ = removeReadOnly(tmp)
		}
	}()
	if err := os.Chmod(tmp, 0o755); err != nil {
		return "", err
	}
	if err := fill(ctx, tmp); err != nil {
		return "", err
	}
	now := e.now()
	if err := os.Chtimes(tmp, now, now); err != nil {
		return "", err
	}
	if err := makeReadOnly(tmp); err != nil {
		return "", err
	}
	if err := syncFS(tmp); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, final); err != nil {
		if fi, lerr := os.Lstat(final); lerr == nil && fi.IsDir() {
			return final, nil
		}
		return "", err
	}
	placed = true
	return final, syncDir(parent)
}

// makeReadOnly strips every write bit below root; dirs stay traversable.
func makeReadOnly(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chmod(p, info.Mode().Perm()&^0o222|info.Mode()&(fs.ModeSetgid|fs.ModeSticky))
	})
}

// removeReadOnly gives the owner write access to every dir below root, which
// unlinking needs, then deletes the tree.
func removeReadOnly(root string) error {
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.Chmod(p, info.Mode().Perm()|0o700)
	})
	if err != nil {
		return err
	}
	return os.RemoveAll(root)
}

// linkModule points the slot's module path at its store entry with a
// relative symlink, so the layout survives mounting data_dir elsewhere.
func (e *Engine) linkModule(slot string, m puppetfile.Module, rec ModuleRecord) error {
	entry, err := e.ensureEntry(m, rec)
	if err != nil {
		return err
	}
	if err := removeModuleDir(slot, rec.Path); err != nil {
		return err
	}
	dst := filepath.Join(slot, filepath.FromSlash(rec.Path))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	target, err := filepath.Rel(filepath.Dir(dst), entry)
	if err != nil {
		return err
	}
	return os.Symlink(target, dst)
}

// linkedTo reports whether the slot's module path already links to rec's
// store entry.
func (e *Engine) linkedTo(slot string, rec ModuleRecord) bool {
	dst := filepath.Join(slot, filepath.FromSlash(rec.Path))
	target, err := os.Readlink(dst)
	if err != nil {
		return false
	}
	want, err := filepath.Rel(filepath.Dir(dst), e.storeEntry(rec.Store))
	return err == nil && target == want
}

// cleanStoreLeftovers removes temp entries an interrupted build left and
// finishes removals an interrupted gc started. The caller holds the lock.
func (e *Engine) cleanStoreLeftovers() error {
	names, err := os.ReadDir(e.storeDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, n := range names {
		if !n.IsDir() {
			continue
		}
		dir := filepath.Join(e.storeDir(), n.Name())
		entries, err := os.ReadDir(dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, ent := range entries {
			if !strings.HasPrefix(ent.Name(), storeTmpPrefix) && !strings.HasPrefix(ent.Name(), trashPrefix) {
				continue
			}
			p := filepath.Join(dir, ent.Name())
			if err := removeReadOnly(p); err != nil {
				errs = append(errs, err)
				continue
			}
			e.log.Info("removed store leftover", "path", p)
		}
	}
	return errors.Join(errs...)
}

// storeRefs returns every store key a slot may use: those recorded in any
// metadata, current or retired, and those linked from slot dirs that have no
// metadata. Any unreadable metadata fails the scan, so gc never guesses.
func (e *Engine) storeRefs() (map[string]bool, error) {
	refs := map[string]bool{}
	dirs, err := e.envDirs()
	if err != nil {
		return nil, err
	}
	for _, dir := range dirs {
		metas, err := loadMetas(dir)
		if err != nil {
			return nil, err
		}
		for _, m := range metas {
			for _, r := range m.Modules {
				if r.Store != "" {
					refs[r.Store] = true
				}
			}
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, ent := range entries {
			n, isMeta, ok := slotNumber(ent.Name())
			if !ok || isMeta || !ent.IsDir() || metas[n] != nil {
				continue
			}
			if err := e.linkedKeys(slotDir(dir, n), refs); err != nil {
				return nil, err
			}
		}
	}
	return refs, nil
}

func (e *Engine) linkedKeys(slot string, refs map[string]bool) error {
	store := e.storeDir() + string(filepath.Separator)
	return filepath.WalkDir(slot, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		t, err := os.Readlink(p)
		if err != nil {
			return err
		}
		if !filepath.IsAbs(t) {
			t = filepath.Join(filepath.Dir(p), t)
		}
		if rel, ok := strings.CutPrefix(filepath.Clean(t), store); ok {
			if parts := strings.SplitN(filepath.ToSlash(rel), "/", 3); len(parts) >= 2 {
				refs[parts[0]+"/"+parts[1]] = true
			}
		}
		return nil
	})
}

// gcStore removes store entries no slot references that were created more
// than retired_retention ago. References are re-read right before removal
// and an entry is renamed aside first, so a crash leaves only a .gc- dir.
func (e *Engine) gcStore() ([]Result, error) {
	if err := e.cleanStoreLeftovers(); err != nil {
		return nil, err
	}
	refs, err := e.storeRefs()
	if err != nil {
		return nil, fmt.Errorf("module store: %w", err)
	}
	var candidates []string
	names, err := os.ReadDir(e.storeDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		if !n.IsDir() {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(e.storeDir(), n.Name()))
		if err != nil {
			return nil, err
		}
		for _, ent := range entries {
			key := n.Name() + "/" + ent.Name()
			if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") || refs[key] {
				continue
			}
			info, err := ent.Info()
			if err != nil {
				return nil, err
			}
			if e.now().Sub(info.ModTime()) >= e.cfg.G10kng.RetiredRetention {
				candidates = append(candidates, key)
			}
		}
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	sort.Strings(candidates)
	if refs, err = e.storeRefs(); err != nil {
		return nil, fmt.Errorf("module store: %w", err)
	}
	var results []Result
	var errs []error
	for _, key := range candidates {
		if refs[key] {
			continue
		}
		if err := e.removeEntry(key); err != nil {
			errs = append(errs, fmt.Errorf("remove store entry %s: %w", key, err))
			continue
		}
		e.log.Info("removed module store entry", "entry", key)
		results = append(results, Result{Env: storeDirName + "/" + key, Action: ActionCollected})
	}
	for _, n := range names {
		_ = os.Remove(filepath.Join(e.storeDir(), n.Name()))
	}
	return results, errors.Join(errs...)
}

func (e *Engine) removeEntry(key string) error {
	entry := e.storeEntry(key)
	trash := filepath.Join(filepath.Dir(entry), trashPrefix+filepath.Base(entry))
	if err := removeReadOnly(trash); err != nil {
		return err
	}
	if err := os.Rename(entry, trash); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return removeReadOnly(trash)
}
