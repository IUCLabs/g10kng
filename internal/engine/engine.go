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
	"github.com/IUCLabs/g10kng/internal/gitauth"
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

// Result kinds; deploy results leave Kind empty.
const (
	KindSlot   = "slot"
	KindModule = "module"
)

type Result struct {
	Env    string
	Action Action
	Slot   int
	SHA    string
	Err    error
	// Kind is set on gc results; a module result's Env is its store key.
	Kind string
}

// ShortSHA is the sha form used in logs and tables.
func ShortSHA(sha string) string { return sha[:min(len(sha), 12)] }

// slowHook is how long a successful hook may run before it is logged at info.
const slowHook = 30 * time.Second

type Engine struct {
	cfg        *config.Config
	log        *slog.Logger
	steps      []BuildStep
	now        func() time.Time
	elapsed    func(start time.Time) time.Duration
	beforeSwap func(env string, slot int) error
	link       func(oldname, newname string) error
	symlink    func(oldname, newname string) error
	rename     func(oldpath, newpath string) error
	remove     func(name string) error
	removeAll  func(path string) error
	fileSem    chan struct{}
	modSem     chan struct{}
	http       *http.Client
	memo       *memo
	runCtx     context.Context
	modules    bool
	noGC       bool
	flusher    flusher
	auth       *gitauth.Provider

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

// WithoutGC skips gc at the end of Deploy.
func WithoutGC() Option { return func(e *Engine) { e.noGC = true } }

func New(cfg *config.Config, opts ...Option) *Engine {
	e := &Engine{
		cfg:       cfg,
		log:       slog.New(slog.DiscardHandler),
		now:       func() time.Time { return time.Now().UTC() },
		elapsed:   func(start time.Time) time.Duration { return time.Since(start).Round(time.Millisecond) },
		caches:    map[string]*cache{},
		link:      os.Link,
		symlink:   os.Symlink,
		rename:    os.Rename,
		remove:    os.Remove,
		removeAll: os.RemoveAll,
		fileSem:   make(chan struct{}, max(cfg.G10kng.Workers, 1)),
		modSem:    make(chan struct{}, max(cfg.G10kng.Workers, 1)),
		http:      &http.Client{Timeout: httpTimeout},
		memo:      newMemo(),
		runCtx:    context.Background(),
		auth:      gitauth.New(cfg.GitAuthRules()),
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
	seed   bool
}

func (e *Engine) dataDir() string { return e.cfg.G10kng.DataDir }

func (e *Engine) seedRef(src config.Source) envRef {
	dir := filepath.Join(e.dataDir(), SeedEnv, src.Name)
	return envRef{name: SeedEnv + "/" + src.Name, source: src.Name, dir: dir, link: filepath.Join(dir, "current"), seed: true}
}

func (e *Engine) cacheFor(remote string) *cache {
	e.mu.Lock()
	defer e.mu.Unlock()
	dir := cacheDir(e.cfg.CacheDir, remote)
	c, ok := e.caches[dir]
	if !ok {
		c = &cache{dir: dir, remote: remote, auth: e.auth}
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
	start := time.Now()

	results := e.removeStaleTmp()
	envs := map[string][]envRef{}
	var seedRefs []envRef
	var sourceNames []string
	failedSources := map[string]bool{}
	for _, src := range e.cfg.Sources {
		sourceNames = append(sourceNames, src.Name)
		c := e.cacheFor(src.Remote)
		fetchStart := time.Now()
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
			e.log.Error("source failed", "env", e.seedRef(src).name, "source", src.Name, "err", err)
			results = append(results, Result{Env: e.seedRef(src).name, Action: ActionFailed, Err: fmt.Errorf("source %s: %w", src.Name, err)})
			continue
		}
		e.log.Debug("fetched source", "source", src.Name, "branches", len(st.branches), "took", e.elapsed(fetchStart))
		for branch, sha := range st.branches {
			name := src.EnvName(branch)
			envs[name] = append(envs[name], envRef{
				name: name, branch: branch, sha: sha, source: src.Name, cache: c,
				dir: filepath.Join(e.dataDir(), name), link: filepath.Join(src.Basedir, name),
			})
		}
		seed := e.seedRef(src)
		seed.branch, seed.sha, seed.cache = st.defaultBranch, st.branches[st.defaultBranch], c
		seedRefs = append(seedRefs, seed)
	}

	selected := map[string]bool{}
	for _, name := range only {
		if _, ok := envs[name]; !ok {
			e.log.Error("deploy failed", "env", name, "err", "no such environment on any source")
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
		var err error
		switch {
		case name == SeedEnv:
			err = errors.New("environment name is reserved")
		case len(refs) > 1:
			var from []string
			for _, r := range refs {
				from = append(from, r.source+":"+r.branch)
			}
			sort.Strings(from)
			err = fmt.Errorf("branches collide: %s", strings.Join(from, ", "))
		default:
			queue = append(queue, refs[0])
			continue
		}
		e.log.Error("deploy failed", "env", name, "err", err)
		results = append(results, Result{Env: name, Action: ActionFailed, Err: err})
	}
	sort.Slice(queue, func(i, j int) bool { return queue[i].name < queue[j].name })
	e.log.Info("deploy started", "sources", strings.Join(sourceNames, ","), "envs", len(queue), "workers", e.cfg.G10kng.Workers,
		"module_mode", e.cfg.G10kng.ModuleMode, "seed_mode", e.cfg.G10kng.SeedMode)

	seeds := map[string]string{}
	for _, seed := range seedRefs {
		cur, _, _ := readCurrent(seed.link, seed.dir)
		prev := ""
		if cur > 0 {
			prev = slotDir(seed.dir, cur)
		}
		results = append(results, e.deployEnv(ctx, seed, prev))
		if cur, _, err := readCurrent(seed.link, seed.dir); err == nil && cur > 0 {
			seeds[seed.source] = slotDir(seed.dir, cur)
		}
	}

	deployed := e.deployAll(ctx, queue, seeds)
	results = append(results, deployed...)
	var flush []string
	for _, r := range deployed {
		if r.Action == ActionDeployed || r.Action == ActionRestored {
			flush = append(flush, r.Env)
		}
	}

	if len(only) == 0 {
		removed, unlinked, err := e.removeGone(envs, failedSources)
		results = append(results, removed...)
		flush = append(flush, unlinked...)
		if err != nil {
			e.log.Error("removal failed", "env", "*", "err", err)
			results = append(results, Result{Env: "*", Action: ActionFailed, Err: err})
		}
	}
	e.flushAll(ctx, flush)
	collected := 0
	if !e.noGC {
		res, err := e.gc(ctx)
		collected = len(res)
		if err != nil {
			e.log.Error("gc failed", "env", "*", "err", err)
			results = append(results, Result{Env: "*", Action: ActionFailed, Err: err})
		}
	}

	sort.SliceStable(results, func(i, j int) bool { return results[i].Env < results[j].Env })
	counts := map[Action]int{}
	for _, r := range results {
		if !isSeed(r.Env) || r.Action == ActionFailed {
			counts[r.Action]++
		}
	}
	e.log.Info("deploy finished", "deployed", counts[ActionDeployed], "restored", counts[ActionRestored], "unchanged", counts[ActionUnchanged],
		"failed", counts[ActionFailed], "removed", counts[ActionRemoved], "collected", collected, "took", e.elapsed(start))
	return results, runError(results)
}

func isSeed(env string) bool { return strings.HasPrefix(env, SeedEnv+"/") }

// RunError summarises a run's failures; each one was logged where it happened.
type RunError struct {
	msg  string
	errs []error
}

func (e *RunError) Error() string   { return e.msg }
func (e *RunError) Unwrap() []error { return e.errs }

const maxFailedNames = 10

func runError(results []Result) error {
	var errs []error
	var failed, other []string
	total := 0
	for _, r := range results {
		envResult := r.Env != "*" && !isSeed(r.Env)
		if envResult {
			total++
		}
		if r.Err == nil {
			continue
		}
		errs = append(errs, fmt.Errorf("%s: %w", r.Env, r.Err))
		if envResult {
			failed = append(failed, r.Env)
		} else {
			other = append(other, fmt.Sprintf("%s: %v", r.Env, r.Err))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	var parts []string
	if len(failed) > 0 {
		names := strings.Join(failed[:min(len(failed), maxFailedNames)], ", ")
		if len(failed) > maxFailedNames {
			names += fmt.Sprintf(" and %d more", len(failed)-maxFailedNames)
		}
		parts = append(parts, fmt.Sprintf("%d of %d environments failed: %s", len(failed), total, names))
	}
	parts = append(parts, other...)
	return &RunError{msg: strings.Join(parts, "; "), errs: errs}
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
		e.log.Error("deploy failed", "env", ref.name, "slot", res.Slot, "sha", ShortSHA(ref.sha), "err", err)
		return res
	}
	if err := os.MkdirAll(ref.dir, 0o755); err != nil {
		return fail(err)
	}
	st, err := e.reconcile(ref, true)
	if err != nil {
		return fail(err)
	}
	prev := st.metas[st.current]
	if prev != nil && prev.SHA == ref.sha {
		fresh, err := e.modulesFresh(ctx, ref, prev)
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
			e.log.Debug("unchanged", "env", ref.name, "slot", st.current, "sha", ShortSHA(ref.sha))
			return res
		}
	}
	start := time.Now()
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
			e.logSwap("restored", ref, n, st.current, prev, m.Modules, start)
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
	e.log.Debug("building slot", "env", ref.name, "slot", n, "branch", ref.branch, "sha", ref.sha)
	b := &Build{Env: ref.name, Branch: ref.branch, Source: ref.source, SHA: ref.sha, Slot: n, Dir: slotDir(ref.dir, n), SeedDir: seedDir, Seed: ref.seed}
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
	e.logSwap("deployed", ref, n, st.current, prev, b.Modules, start)
	return res
}

// logSwap logs a slot swapped in; the previous slot, now retired, is named
// as prev rather than logged on its own.
func (e *Engine) logSwap(msg string, ref envRef, slot, prevSlot int, prev *Metadata, modules []ModuleRecord, start time.Time) {
	attrs := []any{"env", ref.name, "slot", slot}
	if ref.seed {
		msg, attrs = "seed updated", []any{"source", ref.source, "slot", slot}
	}
	if prevSlot > 0 {
		attrs = append(attrs, "prev", prevSlot)
	}
	attrs = append(attrs, "sha", ShortSHA(ref.sha), "took", e.elapsed(start))
	if e.modules {
		var old []ModuleRecord
		if prev != nil {
			old = prev.Modules
		}
		n, list := moduleChanges(old, modules)
		attrs = append(attrs, "modules_changed", n)
		if n > 0 {
			attrs = append(attrs, "modules", list)
		}
	}
	e.log.Info(msg, attrs...)
}

const maxChangedModules = 5

// moduleChanges counts modules added, changed or removed between two slots
// and lists them as name@version (or short sha), removed ones as -name.
func moduleChanges(prev, cur []ModuleRecord) (int, string) {
	old := make(map[string]ModuleRecord, len(prev))
	for _, r := range prev {
		old[r.Path] = r
	}
	var changed []string
	for _, r := range cur {
		if o, ok := old[r.Path]; ok && o == r {
			delete(old, r.Path)
			continue
		}
		delete(old, r.Path)
		v := r.Version
		if r.Type == ModuleGit {
			v = ShortSHA(r.SHA)
		}
		changed = append(changed, r.Name+"@"+v)
	}
	var removed []string
	for _, r := range old {
		removed = append(removed, "-"+r.Name)
	}
	sort.Strings(removed)
	changed = append(changed, removed...)
	list := strings.Join(changed[:min(len(changed), maxChangedModules)], ",")
	if len(changed) > maxChangedModules {
		list += fmt.Sprintf(",+%d more", len(changed)-maxChangedModules)
	}
	return len(changed), list
}

// activate records m as current and swaps the link to it. Reconciling before
// and after keeps metadata consistent with whichever link a crash leaves.
func (e *Engine) activate(ref envRef, m *Metadata) error {
	if _, err := e.reconcile(ref, true); err != nil {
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
	_, err := e.reconcile(ref, false)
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
// source of truth for which slot is current. Callers retiring a slot they
// report themselves pass logDrift false.
func (e *Engine) reconcile(ref envRef, logDrift bool) (envState, error) {
	var st envState
	var err error
	var raw string
	st.current, st.target, raw, err = readCurrentRaw(ref.link, ref.dir)
	if err != nil {
		return st, err
	}
	if st.current > 0 && filepath.IsAbs(raw) {
		slot := slotDir(ref.dir, st.current)
		if rel := relTarget(ref.link, slot); rel != raw {
			if err := swapLink(ref.link, slot); err != nil {
				return st, err
			}
			e.log.Info("relinked relative", "env", ref.name, "slot", st.current, "target", rel)
		}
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
		if logDrift {
			e.log.Info("reconciled metadata", "env", ref.name, "slot", n, "state", m.State)
		}
		if err := writeMeta(ref.dir, m); err != nil {
			return st, err
		}
	}
	return st, nil
}

// removeGone unlinks environments no source provides any more and retires
// their slots; the slot dirs are left for gc. An environment whose owning
// source failed to fetch is kept, since its absence proves nothing. It also
// returns the envs whose links it removed.
func (e *Engine) removeGone(live map[string][]envRef, failedSources map[string]bool) ([]Result, []string, error) {
	links := map[string][]string{}
	entries, err := os.ReadDir(e.dataDir())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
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
			raw, err := os.Readlink(link)
			if err != nil {
				if !errors.Is(err, fs.ErrNotExist) {
					errs = append(errs, err)
				}
				continue
			}
			if sameDir(linkTargetDir(link, raw), filepath.Join(e.dataDir(), ent.Name())) {
				links[ent.Name()] = append(links[ent.Name()], link)
			}
		}
	}
	var results []Result
	var unlinked []string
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
		if len(ls) > 0 && len(envErrs) == 0 {
			unlinked = append(unlinked, name)
		}
		var st envState
		if len(envErrs) == 0 {
			st, err = e.reconcile(envRef{name: name, dir: dir}, false)
			if err != nil {
				envErrs = append(envErrs, err)
			}
		}
		switch {
		case len(envErrs) > 0:
			err := errors.Join(envErrs...)
			e.log.Error("removal failed", "env", name, "err", err)
			results = append(results, Result{Env: name, Action: ActionFailed, Err: err})
		case len(ls) > 0 || st.retired > 0:
			e.log.Info("removed", "env", name, "retired", st.retired)
			results = append(results, Result{Env: name, Action: ActionRemoved})
		}
	}
	return results, unlinked, errors.Join(errs...)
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
	if err := e.cleanStoreLeftovers(); err != nil {
		errs = append(errs, err)
	}
	if len(errs) == 0 {
		return nil
	}
	err = errors.Join(errs...)
	e.log.Error("stale cleanup failed", "env", "*", "err", err)
	return []Result{{Env: "*", Action: ActionFailed, Err: err}}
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

// errAttr is an err attr, or nothing when err is nil.
func errAttr(err error) slog.Attr {
	if err == nil {
		return slog.Attr{}
	}
	return slog.Any("err", err)
}
