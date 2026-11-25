// Package engine builds environment slots and swaps them in atomically.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/IUCLabs/g10kng/internal/config"
)

const SeedEnv = "seed"

const httpTimeout = 10 * time.Minute

type Action string

const (
	ActionDeployed  Action = "deployed"
	ActionRestored  Action = "restored"
	ActionUnchanged Action = "unchanged"
	ActionRemoved   Action = "removed"
	ActionFailed    Action = "failed"
)

type Result struct {
	Env    string
	Action Action
	Slot   int
	SHA    string
	Err    error
}

type Engine struct {
	cfg        *config.Config
	log        *slog.Logger
	steps      []BuildStep
	now        func() time.Time
	beforeSwap func(env string, slot int) error
	link       func(oldname, newname string) error
	remove     func(name string) error
	fileSem    chan struct{}
	modSem     chan struct{}
	http       *http.Client
	memo       *memo
	runCtx     context.Context
	modules    bool

	mu     sync.Mutex
	caches map[string]*cache
}

type Option func(*Engine)

func WithLogger(l *slog.Logger) Option { return func(e *Engine) { e.log = l } }

// WithSteps appends build steps run inside every slot (seed included) after
// the checkout.
func WithSteps(steps ...BuildStep) Option {
	return func(e *Engine) { e.steps = append(e.steps, steps...) }
}

func New(cfg *config.Config, opts ...Option) *Engine {
	e := &Engine{
		cfg:     cfg,
		log:     slog.New(slog.DiscardHandler),
		now:     func() time.Time { return time.Now().UTC() },
		caches:  map[string]*cache{},
		link:    os.Link,
		remove:  os.Remove,
		fileSem: make(chan struct{}, max(cfg.G10kng.Workers, 1)),
		modSem:  make(chan struct{}, max(cfg.G10kng.Workers, 1)),
		http:    &http.Client{Timeout: httpTimeout},
		memo:    newMemo(),
		runCtx:  context.Background(),
	}
	for _, o := range opts {
		o(e)
	}
	return e
}

// envRef is one deployable environment: its slots live in dir and link is the
// symlink naming the current slot.
type envRef struct {
	name   string
	branch string
	sha    string
	source string
	cache  *cache
	dir    string
	link   string
}

func (e *Engine) dataDir() string { return e.cfg.G10kng.DataDir }

func (e *Engine) seedRef(src config.Source) envRef {
	dir := filepath.Join(e.dataDir(), SeedEnv, src.Name)
	return envRef{name: SeedEnv + "/" + src.Name, source: src.Name, dir: dir, link: filepath.Join(dir, "current")}
}

func (e *Engine) cacheFor(remote string) *cache {
	e.mu.Lock()
	defer e.mu.Unlock()
	dir := cacheDir(e.cfg.CacheDir, remote)
	c, ok := e.caches[dir]
	if !ok {
		c = &cache{dir: dir, remote: remote}
		e.caches[dir] = c
	}
	return c
}

// Deploy refreshes the seeds, then builds every environment (or only those
// named) whose branch head differs from its current slot.
func (e *Engine) Deploy(ctx context.Context, only []string) ([]Result, error) {
	unlock, err := acquireLock(ctx, filepath.Join(e.dataDir(), ".lock"), e.log)
	if err != nil {
		return nil, err
	}
	defer unlock()
	e.memo, e.runCtx = newMemo(), ctx

	results := e.removeStaleTmp()
	envs := map[string][]envRef{}
	seeds := map[string]string{}
	failedSources := map[string]bool{}
	for _, src := range e.cfg.Sources {
		c := e.cacheFor(src.Remote)
		st, err := c.sync(ctx)
		switch {
		case err != nil:
		case len(st.branches) == 0:
			err = errors.New("remote has no branches")
		case st.branches[st.defaultBranch] == "":
			err = errors.New("no default branch on remote")
		}
		if err != nil {
			failedSources[src.Name] = true
			results = append(results, Result{Env: e.seedRef(src).name, Action: ActionFailed, Err: fmt.Errorf("source %s: %w", src.Name, err)})
			continue
		}
		for branch, sha := range st.branches {
			name := src.EnvName(branch)
			envs[name] = append(envs[name], envRef{
				name: name, branch: branch, sha: sha, source: src.Name, cache: c,
				dir: filepath.Join(e.dataDir(), name), link: filepath.Join(src.Basedir, name),
			})
		}
		seed := e.seedRef(src)
		seed.branch, seed.sha, seed.cache = st.defaultBranch, st.branches[st.defaultBranch], c
		cur, _, _ := readCurrent(seed.link, seed.dir)
		prev := ""
		if cur > 0 {
			prev = slotDir(seed.dir, cur)
		}
		results = append(results, e.deployEnv(ctx, seed, prev))
		if cur, _, err := readCurrent(seed.link, seed.dir); err == nil && cur > 0 {
			seeds[src.Name] = slotDir(seed.dir, cur)
		}
	}

	selected := map[string]bool{}
	for _, name := range only {
		if _, ok := envs[name]; !ok {
			results = append(results, Result{Env: name, Action: ActionFailed, Err: errors.New("no such environment on any source")})
			continue
		}
		selected[name] = true
	}

	var queue []envRef
	for name, refs := range envs {
		if len(only) > 0 && !selected[name] {
			continue
		}
		switch {
		case name == SeedEnv:
			results = append(results, Result{Env: name, Action: ActionFailed, Err: errors.New("environment name is reserved")})
		case len(refs) > 1:
			var from []string
			for _, r := range refs {
				from = append(from, r.source+":"+r.branch)
			}
			sort.Strings(from)
			results = append(results, Result{Env: name, Action: ActionFailed, Err: fmt.Errorf("branches collide: %s", strings.Join(from, ", "))})
		default:
			queue = append(queue, refs[0])
		}
	}
	results = append(results, e.deployAll(ctx, queue, seeds)...)

	if len(only) == 0 {
		removed, err := e.removeGone(envs, failedSources)
		results = append(results, removed...)
		if err != nil {
			results = append(results, Result{Env: "*", Action: ActionFailed, Err: err})
		}
	}
	if err := e.gcFailed(ctx); err != nil {
		results = append(results, Result{Env: "*", Action: ActionFailed, Err: err})
	}

	sort.SliceStable(results, func(i, j int) bool { return results[i].Env < results[j].Env })
	var errs []error
	for _, r := range results {
		if r.Err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.Env, r.Err))
		}
	}
	return results, errors.Join(errs...)
}

func (e *Engine) deployAll(ctx context.Context, queue []envRef, seeds map[string]string) []Result {
	results := make([]Result, len(queue))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range max(e.cfg.G10kng.Workers, 1) {
		wg.Go(func() {
			for i := range jobs {
				results[i] = e.deployEnv(ctx, queue[i], seeds[queue[i].source])
			}
		})
	}
	for i := range queue {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return results
}

func (e *Engine) deployEnv(ctx context.Context, ref envRef, seedDir string) Result {
	res := Result{Env: ref.name, SHA: ref.sha}
	fail := func(err error) Result {
		res.Action, res.Err = ActionFailed, err
		e.log.Error("deploy failed", "env", ref.name, "slot", res.Slot, "err", err)
		return res
	}
	if err := os.MkdirAll(ref.dir, 0o755); err != nil {
		return fail(err)
	}
	st, err := e.reconcile(ref)
	if err != nil {
		return fail(err)
	}
	if m := st.metas[st.current]; m != nil && m.SHA == ref.sha {
		fresh, err := e.modulesFresh(ctx, ref, m)
		var modErr *ModuleError
		if errors.As(err, &modErr) {
			e.log.Warn("module freshness check failed; keeping current slot", "env", ref.name, "slot", st.current, "module", modErr.Name, "err", modErr.Err)
			fresh, err = true, nil
		}
		if err != nil {
			return fail(err)
		}
		if fresh {
			res.Action, res.Slot = ActionUnchanged, st.current
			return res
		}
	}
	if n := st.reusable(ref.dir, ref.sha); n > 0 {
		m := st.metas[n]
		fresh, err := e.modulesFresh(ctx, ref, m)
		if err != nil {
			return fail(err)
		}
		if fresh {
			res.Slot = n
			if err := e.activate(ref, m); err != nil {
				return fail(err)
			}
			res.Action = ActionRestored
			e.log.Info("restored", "env", ref.name, "slot", n, "sha", ref.sha)
			return res
		}
	}
	n, err := nextSlot(ref.dir)
	if err != nil {
		return fail(err)
	}
	res.Slot = n
	if err := writeLastSlot(ref.dir, n); err != nil {
		return fail(err)
	}
	b := &Build{Env: ref.name, Branch: ref.branch, Source: ref.source, SHA: ref.sha, Slot: n, Dir: slotDir(ref.dir, n), SeedDir: seedDir}
	start := time.Now()
	if err := e.build(ctx, ref.cache, b); err != nil {
		return fail(err)
	}
	if err := syncFS(b.Dir); err != nil {
		return fail(fmt.Errorf("sync slot: %w", err))
	}
	m := &Metadata{Env: ref.name, Branch: ref.branch, Source: ref.source, SHA: ref.sha, Slot: n, CreatedAt: e.now(), Modules: b.Modules}
	if err := e.activate(ref, m); err != nil {
		return fail(err)
	}
	res.Action = ActionDeployed
	e.log.Info("deployed", "env", ref.name, "slot", n, "sha", ref.sha, "seeded", seedDir != "", "took", time.Since(start).Round(time.Millisecond))
	return res
}

// activate records m as current and swaps the link to it. Reconciling before
// and after keeps metadata consistent with whichever link a crash leaves.
func (e *Engine) activate(ref envRef, m *Metadata) error {
	if _, err := e.reconcile(ref); err != nil {
		return err
	}
	m.State, m.RetiredAt = StateCurrent, nil
	if err := writeMeta(ref.dir, m); err != nil {
		return err
	}
	if e.beforeSwap != nil {
		if err := e.beforeSwap(ref.name, m.Slot); err != nil {
			return err
		}
	}
	if err := swapLink(ref.link, slotDir(ref.dir, m.Slot)); err != nil {
		return err
	}
	_, err := e.reconcile(ref)
	return err
}

type envState struct {
	current int
	target  string
	metas   map[int]*Metadata
	retired int
}

// reusable returns the newest fully built, non-current slot already at sha.
func (s envState) reusable(dir, sha string) int {
	best := 0
	for n, m := range s.metas {
		if n == s.current || m.SHA != sha || n < best {
			continue
		}
		if fi, err := os.Stat(slotDir(dir, n)); err == nil && fi.IsDir() {
			best = n
		}
	}
	return best
}

// reconcile rewrites slot metadata to agree with the link, which is the only
// source of truth for which slot is current.
func (e *Engine) reconcile(ref envRef) (envState, error) {
	var st envState
	var err error
	st.current, st.target, err = readCurrent(ref.link, ref.dir)
	if err != nil {
		return st, err
	}
	if st.metas, err = loadMetas(ref.dir); err != nil {
		return st, err
	}
	for n, m := range st.metas {
		switch {
		case n == st.current && m.State != StateCurrent:
			m.State, m.RetiredAt = StateCurrent, nil
		case n != st.current && m.State != StateRetired:
			t := e.now()
			m.State, m.RetiredAt = StateRetired, &t
			st.retired++
		default:
			continue
		}
		e.log.Info("reconciled metadata", "env", ref.name, "slot", n, "state", m.State)
		if err := writeMeta(ref.dir, m); err != nil {
			return st, err
		}
	}
	return st, nil
}

// removeGone unlinks environments no source provides any more and retires
// their slots; the slot dirs are left for gc. An environment whose owning
// source failed to fetch is kept, since its absence proves nothing.
func (e *Engine) removeGone(live map[string][]envRef, failedSources map[string]bool) ([]Result, error) {
	links := map[string][]string{}
	entries, err := os.ReadDir(e.dataDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, ent := range entries {
		if ent.IsDir() && ent.Name() != SeedEnv && !strings.HasPrefix(ent.Name(), ".") {
			links[ent.Name()] = nil
		}
	}
	var errs []error
	for _, basedir := range e.basedirs() {
		entries, err := os.ReadDir(basedir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, ent := range entries {
			if ent.Type()&fs.ModeSymlink == 0 || strings.HasPrefix(ent.Name(), ".") {
				continue
			}
			link := filepath.Join(basedir, ent.Name())
			target, err := os.Readlink(link)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					errs = append(errs, err)
				}
				continue
			}
			if filepath.Dir(target) == filepath.Join(e.dataDir(), ent.Name()) {
				links[ent.Name()] = append(links[ent.Name()], link)
			}
		}
	}
	var results []Result
	for name, ls := range links {
		if _, ok := live[name]; ok {
			continue
		}
		dir := filepath.Join(e.dataDir(), name)
		if len(failedSources) > 0 && !e.ownedByFetched(dir, failedSources) {
			continue
		}
		var envErrs []error
		for _, l := range ls {
			if err := e.remove(l); err != nil && !errors.Is(err, fs.ErrNotExist) {
				envErrs = append(envErrs, err)
			}
		}
		var st envState
		if len(envErrs) == 0 {
			st, err = e.reconcile(envRef{name: name, dir: dir})
			if err != nil {
				envErrs = append(envErrs, err)
			}
		}
		switch {
		case len(envErrs) > 0:
			results = append(results, Result{Env: name, Action: ActionFailed, Err: errors.Join(envErrs...)})
		case len(ls) > 0 || st.retired > 0:
			e.log.Info("removed", "env", name)
			results = append(results, Result{Env: name, Action: ActionRemoved})
		}
	}
	return results, errors.Join(errs...)
}

// ownedByFetched reports whether every slot of the environment in dir came
// from a source that fetched this run; unknown ownership counts as not.
func (e *Engine) ownedByFetched(dir string, failedSources map[string]bool) bool {
	metas, err := loadMetas(dir)
	if err != nil || len(metas) == 0 {
		return false
	}
	for _, m := range metas {
		if m.Source == "" || failedSources[m.Source] {
			return false
		}
	}
	return true
}

const tmpLinkSuffix = ".g10kng-tmp"

// removeStaleTmp deletes temporary links a crash left between creating them
// and renaming them over the real link, and module export dirs it orphaned.
func (e *Engine) removeStaleTmp() []Result {
	dirs := e.basedirs()
	for _, src := range e.cfg.Sources {
		dirs = append(dirs, e.seedRef(src).dir)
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
			name := ent.Name()
			if ent.Type()&fs.ModeSymlink == 0 || !strings.HasPrefix(name, ".") || !strings.HasSuffix(name, tmpLinkSuffix) {
				continue
			}
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
				continue
			}
			e.log.Info("removed stale temporary link", "path", filepath.Join(dir, name))
		}
	}
	entries, err := os.ReadDir(e.cfg.CacheDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	for _, ent := range entries {
		if !ent.IsDir() || !strings.HasPrefix(ent.Name(), exportTmpPrefix) {
			continue
		}
		p := filepath.Join(e.cfg.CacheDir, ent.Name())
		if err := os.RemoveAll(p); err != nil {
			errs = append(errs, err)
			continue
		}
		e.log.Info("removed stale export dir", "path", p)
	}
	if len(errs) == 0 {
		return nil
	}
	return []Result{{Env: "*", Action: ActionFailed, Err: errors.Join(errs...)}}
}

// gcFailed removes slot dirs that never got metadata (failed builds) and are
// not a link target, then prunes their worktree entries from the caches.
func (e *Engine) gcFailed(ctx context.Context) error {
	targets := map[string]bool{}
	var envDirs []string
	addLinks := func(dir string) error {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, ent := range entries {
			if ent.Type()&fs.ModeSymlink == 0 {
				continue
			}
			if t, err := os.Readlink(filepath.Join(dir, ent.Name())); err == nil {
				targets[filepath.Clean(t)] = true
			}
		}
		return nil
	}
	var errs []error
	for _, b := range e.basedirs() {
		if err := addLinks(b); err != nil {
			errs = append(errs, err)
		}
	}
	for _, parent := range []string{e.dataDir(), filepath.Join(e.dataDir(), SeedEnv)} {
		entries, err := os.ReadDir(parent)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
		for _, ent := range entries {
			if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") || (parent == e.dataDir() && ent.Name() == SeedEnv) {
				continue
			}
			dir := filepath.Join(parent, ent.Name())
			envDirs = append(envDirs, dir)
			if parent != e.dataDir() {
				if err := addLinks(dir); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	for _, dir := range envDirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, ent := range entries {
			n, isMeta, ok := slotNumber(ent.Name())
			if !ok || isMeta || !ent.IsDir() {
				continue
			}
			slot := slotDir(dir, n)
			if _, err := os.Lstat(metaPath(dir, n)); targets[slot] || !errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err := os.RemoveAll(slot); err != nil {
				errs = append(errs, err)
				continue
			}
			e.log.Info("removed failed slot", "dir", slot)
		}
	}
	e.mu.Lock()
	caches := make([]*cache, 0, len(e.caches))
	for _, c := range e.caches {
		caches = append(caches, c)
	}
	e.mu.Unlock()
	for _, c := range caches {
		if err := c.pruneWorktrees(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) basedirs() []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range e.cfg.Sources {
		if !seen[s.Basedir] {
			seen[s.Basedir] = true
			out = append(out, s.Basedir)
		}
	}
	return out
}
