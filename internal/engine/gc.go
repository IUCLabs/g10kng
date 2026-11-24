package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const ActionCollected Action = "collected"

const trashPrefix = ".gc-"

// GC takes the deploy lock and removes expired retired slots and failed
// builds.
func (e *Engine) GC(ctx context.Context) ([]Result, error) {
	unlock, err := acquireLock(ctx, filepath.Join(e.dataDir(), ".lock"), e.log)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return e.gc(ctx, nil)
}

// gc runs under the deploy lock. A slot is removed when no link targets it and
// it either has no metadata (a failed build) or was retired longer than
// retired_retention ago. Its dir is renamed aside before deletion and its
// metadata removed last, so a crash never leaves a half-deleted slot that
// metadata still offers for reuse. Env dirs left empty are removed only for
// envs known to be gone from every source (live non-nil), since .last-slot
// must outlive failed builds of a live env.
func (e *Engine) gc(ctx context.Context, live map[string]bool) ([]Result, error) {
	var errs []error
	if err := e.removeAll(filepath.Join(e.dataDir(), hooksTmpDir)); err != nil {
		errs = append(errs, err)
	}
	envDirs, err := e.envDirs()
	if err != nil {
		errs = append(errs, err)
	}
	var results []Result
	for _, dir := range envDirs {
		res, err := e.gcEnv(dir, live)
		results = append(results, res...)
		if err != nil {
			errs = append(errs, err)
		}
	}
	for _, c := range e.allCaches() {
		if err := c.pruneWorktrees(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return results, errors.Join(errs...)
}

func (e *Engine) envDirs() ([]string, error) {
	var dirs []string
	var errs []error
	for _, parent := range []string{e.dataDir(), filepath.Join(e.dataDir(), SeedEnv)} {
		entries, err := os.ReadDir(parent)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
		for _, ent := range entries {
			if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") || (parent == e.dataDir() && ent.Name() == SeedEnv) {
				continue
			}
			dirs = append(dirs, filepath.Join(parent, ent.Name()))
		}
	}
	return dirs, errors.Join(errs...)
}

// linkTargets maps every slot a basedir or seed link points at; it is read
// afresh before each removal so a link changed since gc started is honoured.
func (e *Engine) linkTargets() (map[string]bool, error) {
	targets := map[string]bool{}
	dirs := e.basedirs()
	for _, src := range e.cfg.Sources {
		dirs = append(dirs, e.seedRef(src).dir)
	}
	seedParent := filepath.Join(e.dataDir(), SeedEnv)
	if entries, err := os.ReadDir(seedParent); err == nil {
		for _, ent := range entries {
			if ent.IsDir() {
				dirs = append(dirs, filepath.Join(seedParent, ent.Name()))
			}
		}
	}
	var errs []error
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, ent := range entries {
			if ent.Type()&fs.ModeSymlink == 0 {
				continue
			}
			t, err := os.Readlink(filepath.Join(dir, ent.Name()))
			if err != nil {
				continue
			}
			if !filepath.IsAbs(t) {
				t = filepath.Join(dir, t)
			}
			targets[filepath.Clean(t)] = true
		}
	}
	return targets, errors.Join(errs...)
}

func (e *Engine) gcEnv(dir string, live map[string]bool) ([]Result, error) {
	name, _ := filepath.Rel(e.dataDir(), dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var errs []error
	slots := map[int]bool{}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), trashPrefix) {
			if err := e.removeAll(filepath.Join(dir, ent.Name())); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if n, isMeta, ok := slotNumber(ent.Name()); ok && (isMeta || ent.IsDir()) {
			slots[n] = true
		}
	}
	metas, err := loadMetas(dir)
	if err != nil {
		return nil, errors.Join(append(errs, err)...)
	}
	nums := make([]int, 0, len(slots))
	for n := range slots {
		nums = append(nums, n)
	}
	sort.Ints(nums)

	var results []Result
	for _, n := range nums {
		m := metas[n]
		slot := slotDir(dir, n)
		var reason string
		switch {
		case m == nil:
			reason = "failed build"
		case m.State == StateRetired && m.RetiredAt != nil && e.now().Sub(*m.RetiredAt) >= e.cfg.G10kng.RetiredRetention:
			reason = "retired " + m.RetiredAt.Format(time.RFC3339)
		default:
			continue
		}
		targets, err := e.linkTargets()
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if targets[slot] {
			continue
		}
		if err := e.removeSlot(dir, n); err != nil {
			errs = append(errs, fmt.Errorf("remove slot %s: %w", slot, err))
			continue
		}
		res := Result{Env: name, Action: ActionCollected, Slot: n}
		if m != nil {
			if err := os.Remove(metaPath(dir, n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
				continue
			}
			res.SHA = m.SHA
		}
		e.log.Info("removed slot", "env", name, "slot", n, "reason", reason)
		results = append(results, res)
	}
	if len(errs) == 0 && live != nil && !live[name] && filepath.Dir(dir) == e.dataDir() {
		if err := e.removeIfEmpty(dir); err != nil {
			errs = append(errs, err)
		}
	}
	return results, errors.Join(errs...)
}

// removeSlot renames the slot dir aside, so it stops existing as a slot in
// one step, then deletes it.
func (e *Engine) removeSlot(dir string, n int) error {
	trash := filepath.Join(dir, trashPrefix+strconv.Itoa(n))
	if err := e.removeAll(trash); err != nil {
		return err
	}
	if err := os.Rename(slotDir(dir, n), trash); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return e.removeAll(trash)
}

// removeIfEmpty deletes the dir of a gone env once it holds nothing but
// g10kng's own dotfiles. .last-slot goes with it: with no slot, metadata or
// link of the env left, a recreated branch restarting at slot 1 cannot be
// confused with anything.
func (e *Engine) removeIfEmpty(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		if !ent.Type().IsRegular() || !strings.HasPrefix(ent.Name(), ".") {
			return nil
		}
	}
	targets, err := e.linkTargets()
	if err != nil {
		return err
	}
	for t := range targets {
		if filepath.Dir(t) == dir {
			return nil
		}
	}
	if err := e.removeAll(dir); err != nil {
		return err
	}
	e.log.Info("removed empty environment dir", "dir", dir)
	return nil
}

// allCaches returns every bare repo under cachedir, so a standalone gc prunes
// worktrees of caches this process never synced.
func (e *Engine) allCaches() []*cache {
	e.mu.Lock()
	byDir := make(map[string]*cache, len(e.caches))
	for dir, c := range e.caches {
		byDir[dir] = c
	}
	e.mu.Unlock()
	if entries, err := os.ReadDir(e.cfg.CacheDir); err == nil {
		for _, ent := range entries {
			dir := filepath.Join(e.cfg.CacheDir, ent.Name())
			if _, ok := byDir[dir]; ok || !ent.IsDir() || !strings.HasSuffix(ent.Name(), ".git") {
				continue
			}
			if _, err := os.Stat(filepath.Join(dir, "HEAD")); err == nil {
				byDir[dir] = &cache{dir: dir}
			}
		}
	}
	out := make([]*cache, 0, len(byDir))
	for _, c := range byDir {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].dir < out[j].dir })
	return out
}
