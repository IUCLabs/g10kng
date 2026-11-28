package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/IUCLabs/g10kng/internal/config"
	"github.com/IUCLabs/g10kng/internal/forge"
	"github.com/IUCLabs/g10kng/internal/puppetfile"
	"go.yaml.in/yaml/v3"
)

const (
	ModuleGit   = "git"
	ModuleForge = "forge"
)

// ModuleRecord is how one Puppetfile module resolved in a slot. Two slots
// whose records match hold identical module contents at Path.
type ModuleRecord struct {
	Name    string `yaml:"name"`
	Path    string `yaml:"path"`
	Type    string `yaml:"type"`
	Source  string `yaml:"source"`
	SHA     string `yaml:"sha,omitempty"`
	Version string `yaml:"version,omitempty"`
	// Store is the module store key the module links to; empty when inline.
	Store string `yaml:"store,omitempty"`
}

// WithModules deploys the slot's Puppetfile modules as a build step, ordered
// among WithSteps steps by option position.
func WithModules() Option {
	return func(e *Engine) {
		e.modules = true
		e.steps = append(e.steps, e.deployModules)
	}
}

// ModuleError is a failure to resolve or materialise one Puppetfile module.
type ModuleError struct {
	Name string
	Line int
	Err  error
}

func (e *ModuleError) Error() string {
	return fmt.Sprintf("module %s (Puppetfile line %d): %v", e.Name, e.Line, e.Err)
}

func (e *ModuleError) Unwrap() error { return e.Err }

const moduleTmpPrefix = ".g10kng-module-"

var fullSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// memo runs each keyed call once per deploy and shares its result, so a
// module remote or Forge release used by many environments is fetched once.
// Calls run under the deploy's context: one environment failing must not
// cancel a fetch another environment is waiting on.
type memo struct {
	mu    sync.Mutex
	calls map[string]*memoCall
}

type memoCall struct {
	once sync.Once
	val  string
	err  error
}

func newMemo() *memo { return &memo{calls: map[string]*memoCall{}} }

func (m *memo) do(key string, fn func() (string, error)) (string, error) {
	m.mu.Lock()
	c, ok := m.calls[key]
	if !ok {
		c = &memoCall{}
		m.calls[key] = c
	}
	m.mu.Unlock()
	c.once.Do(func() { c.val, c.err = fn() })
	return c.val, c.err
}

func (e *Engine) forgeClient() *forge.Client {
	key := forge.CacheKey(e.cfg.Forge.BaseURL)
	return &forge.Client{
		BaseURL:  e.cfg.Forge.BaseURL,
		HTTP:     e.http,
		CacheDir: filepath.Join(e.cfg.CacheDir, "forge", config.SanitizeEnvName(key)),
	}
}

func (e *Engine) deployModules(ctx context.Context, b *Build) error {
	pf, err := readPuppetfile(func() ([]byte, error) { return os.ReadFile(filepath.Join(b.Dir, "Puppetfile")) })
	if err != nil {
		return err
	}
	if pf.Forge != "" && !forge.SameForge(pf.Forge, e.cfg.Forge.BaseURL) {
		e.log.Warn("Puppetfile forge differs from forge.baseurl; using forge.baseurl", "env", b.Env, "puppetfile_forge", forge.CacheKey(pf.Forge), "baseurl", forge.CacheKey(e.cfg.Forge.BaseURL))
	}
	seed, err := e.seedModules(b)
	if err != nil {
		return fmt.Errorf("read seed modules: %w", err)
	}
	recs, err := e.resolveModules(ctx, pf, b.Branch, seed)
	if err != nil {
		return err
	}

	if err := checkUntracked(ctx, b.Dir, pf, recs); err != nil {
		return err
	}

	want := map[string]bool{}
	for _, r := range recs {
		want[r.Path] = true
	}
	var gone []string
	for p, r := range seed {
		if !want[p] && r.Store == "" {
			gone = append(gone, p)
		}
	}
	slices.Sort(gone)
	if err := checkLeftovers(ctx, b.Dir, gone); err != nil {
		return err
	}
	for _, p := range gone {
		if err := removeModuleDir(b.Dir, p); err != nil {
			return fmt.Errorf("remove module %s: %w", p, err)
		}
	}
	var todo, kept []int
	for i, r := range recs {
		if r.Store == "" {
			if old, ok := seed[r.Path]; ok && old == r {
				if fi, err := os.Lstat(filepath.Join(b.Dir, r.Path)); err == nil && fi.IsDir() {
					kept = append(kept, i)
					continue
				}
			}
		}
		todo = append(todo, i)
	}
	dirty := map[string]bool{}
	for _, i := range todo {
		dirty[path.Dir(recs[i].Path)] = true
	}
	var moved []int
	for _, i := range kept {
		if dirty[path.Dir(recs[i].Path)] {
			moved = append(moved, i)
		}
	}
	if err := e.placeModules(ctx, b.Dir, pf, recs, todo, moved); err != nil {
		return err
	}
	b.Modules = recs
	return nil
}

// checkUntracked refuses module dirs holding control-repo content: replacing
// them would drop tracked files while the metadata still names the commit.
func checkUntracked(ctx context.Context, slot string, pf *puppetfile.Puppetfile, recs []ModuleRecord) error {
	paths := make([]string, len(recs))
	for i, r := range recs {
		paths[i] = r.Path
	}
	tracked, i, err := trackedUnder(ctx, slot, paths)
	if err != nil || tracked == "" {
		return err
	}
	if i < 0 {
		return fmt.Errorf("module dir holds %s tracked by the control repository", tracked)
	}
	m := pf.Modules[i]
	return fmt.Errorf("module %s (Puppetfile line %d): %s holds %s tracked by the control repository", m.Name, m.Line, recs[i].Path, tracked)
}

// checkLeftovers refuses to remove seed module dirs this environment's
// control repository tracks files in.
func checkLeftovers(ctx context.Context, slot string, paths []string) error {
	for _, p := range paths {
		if err := checkModulePath(slot, p); err != nil {
			return err
		}
	}
	tracked, i, err := trackedUnder(ctx, slot, paths)
	if err != nil || tracked == "" {
		return err
	}
	if i < 0 {
		return fmt.Errorf("seed module dir holds %s tracked by the control repository", tracked)
	}
	return fmt.Errorf("seed module dir %s holds %s tracked by the control repository", paths[i], tracked)
}

// trackedUnder returns the first file the slot's index tracks under any of
// paths and the index of the path holding it, or -1 when none matches.
func trackedUnder(ctx context.Context, slot string, paths []string) (string, int, error) {
	if len(paths) == 0 {
		return "", -1, nil
	}
	args := []string{"ls-files", "-z", "--"}
	for _, p := range paths {
		args = append(args, ":(literal)"+p)
	}
	out, err := runGit(ctx, slot, args...)
	if err != nil {
		return "", -1, err
	}
	tracked, _, _ := strings.Cut(out, "\x00")
	if tracked == "" {
		return "", -1, nil
	}
	for i, p := range paths {
		if tracked == p || strings.HasPrefix(tracked, p+"/") {
			return tracked, i, nil
		}
	}
	return tracked, -1, nil
}

func readPuppetfile(read func() ([]byte, error)) (*puppetfile.Puppetfile, error) {
	data, err := read()
	if errors.Is(err, fs.ErrNotExist) {
		return &puppetfile.Puppetfile{ModuleDir: puppetfile.DefaultModuleDir}, nil
	}
	if err != nil {
		return nil, err
	}
	pf, err := puppetfile.Parse(string(data))
	if err != nil {
		return nil, fmt.Errorf("parse Puppetfile: %w", err)
	}
	return pf, nil
}

// resolveModules pins every module of pf. prev supplies the version kept by
// Forge modules declared without one.
func (e *Engine) resolveModules(ctx context.Context, pf *puppetfile.Puppetfile, branch string, prev map[string]ModuleRecord) ([]ModuleRecord, error) {
	recs := make([]ModuleRecord, len(pf.Modules))
	all := make([]int, len(pf.Modules))
	for i := range all {
		all[i] = i
	}
	err := e.eachModule(ctx, all, func(ctx context.Context, i int) error {
		m := pf.Modules[i]
		rec, err := e.resolveModule(ctx, branch, m, m.Dir(pf.ModuleDir), prev)
		if err != nil {
			return &ModuleError{Name: m.Name, Line: m.Line, Err: err}
		}
		if e.storeMode() {
			rec.Store = storeKey(rec)
		}
		recs[i] = rec
		return nil
	})
	return recs, err
}

// modulesFresh reports whether slot metadata m still matches what its
// Puppetfile resolves to now, so a slot whose control sha is unchanged is
// rebuilt when a module branch, tag or :latest release moved.
func (e *Engine) modulesFresh(ctx context.Context, ref envRef, m *Metadata) (bool, error) {
	if !e.modules {
		return true, nil
	}
	pf, err := readPuppetfile(func() ([]byte, error) { return ref.cache.file(ctx, m.SHA, "Puppetfile") })
	if err != nil {
		return false, err
	}
	prev := map[string]ModuleRecord{}
	for _, r := range m.Modules {
		prev[r.Path] = r
	}
	recs, err := e.resolveModules(ctx, pf, ref.branch, prev)
	if err != nil {
		return false, err
	}
	return slices.Equal(recs, m.Modules), nil
}

// seedModules returns the seed slot's module records by path when this slot
// was hardlinked from it, so unchanged modules can stay shared.
func (e *Engine) seedModules(b *Build) (map[string]ModuleRecord, error) {
	if b.SeedDir == "" || e.cfg.G10kng.SeedMode == config.SeedModeCheckout {
		return nil, nil
	}
	n, isMeta, ok := slotNumber(filepath.Base(b.SeedDir))
	if !ok || isMeta {
		return nil, fmt.Errorf("%s is not a slot dir", b.SeedDir)
	}
	data, err := os.ReadFile(metaPath(filepath.Dir(b.SeedDir), n))
	if err != nil {
		return nil, err
	}
	var m Metadata
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	out := map[string]ModuleRecord{}
	for _, r := range m.Modules {
		out[r.Path] = r
	}
	return out, nil
}

func (e *Engine) eachModule(ctx context.Context, idx []int, fn func(context.Context, int) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg       sync.WaitGroup
		once     sync.Once
		firstErr error
	)
loop:
	for _, i := range idx {
		select {
		case e.modSem <- struct{}{}:
		case <-ctx.Done():
			break loop
		}
		if ctx.Err() != nil {
			<-e.modSem
			break
		}
		wg.Go(func() {
			defer func() { <-e.modSem }()
			if err := fn(ctx, i); err != nil {
				once.Do(func() { firstErr = err; cancel() })
			}
		})
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

func (e *Engine) resolveModule(ctx context.Context, branch string, m puppetfile.Module, dir string, seed map[string]ModuleRecord) (ModuleRecord, error) {
	if m.Kind == puppetfile.KindForge {
		return e.resolveForge(ctx, m, dir, seed)
	}
	c := e.cacheFor(m.Git)
	defaultBranch, err := e.memo.do("git\x00"+c.dir, func() (string, error) {
		start := time.Now()
		b, err := c.syncModule(e.runCtx)
		e.log.Debug("fetched module remote", "remote", redactURL(m.Git), "took", e.elapsed(start), errAttr(err))
		return b, err
	})
	if err != nil {
		return ModuleRecord{}, err
	}
	sha, err := resolveRef(ctx, c, m, branch, defaultBranch)
	if err != nil {
		return ModuleRecord{}, err
	}
	return ModuleRecord{Name: m.Name, Path: dir, Type: ModuleGit, Source: redactURL(m.Git), SHA: sha}, nil
}

func resolveRef(ctx context.Context, c *cache, m puppetfile.Module, envBranch, defaultBranch string) (string, error) {
	if strings.HasPrefix(m.Ref, "-") {
		return "", fmt.Errorf("invalid ref %q", m.Ref)
	}
	var candidates []string
	switch {
	case m.ControlBranch:
		candidates = []string{"refs/heads/" + envBranch}
		if m.DefaultBranch != "" {
			candidates = append(candidates, "refs/heads/"+m.DefaultBranch)
		}
	case m.RefType == puppetfile.RefBranch:
		candidates = []string{"refs/heads/" + m.Ref}
	case m.RefType == puppetfile.RefTag:
		candidates = []string{"refs/tags/" + m.Ref}
	case m.RefType == puppetfile.RefCommit:
		candidates = []string{m.Ref}
	case m.RefType == puppetfile.RefRef:
		candidates = []string{"refs/tags/" + m.Ref, "refs/heads/" + m.Ref, m.Ref}
	default:
		if defaultBranch == "" {
			return "", errors.New("no ref given and the remote has no default branch")
		}
		candidates = []string{"refs/heads/" + defaultBranch}
	}
	for _, rev := range candidates {
		if sha := c.commit(ctx, rev); sha != "" {
			return sha, nil
		}
	}
	if (m.RefType == puppetfile.RefCommit || m.RefType == puppetfile.RefRef) && fullSHA.MatchString(m.Ref) {
		if err := c.fetchCommit(ctx, m.Ref); err != nil {
			return "", err
		}
		if sha := c.commit(ctx, m.Ref); sha != "" {
			return sha, nil
		}
	}
	if m.ControlBranch {
		if m.DefaultBranch == "" {
			return "", fmt.Errorf("branch %q not found and no :default_branch set", envBranch)
		}
		return "", fmt.Errorf("neither branch %q nor default branch %q found", envBranch, m.DefaultBranch)
	}
	return "", fmt.Errorf("%s %q not found", refKind(m.RefType), m.Ref)
}

func refKind(t puppetfile.RefType) string {
	if t == puppetfile.RefNone {
		return "ref"
	}
	return string(t)
}

func (e *Engine) resolveForge(ctx context.Context, m puppetfile.Module, dir string, seed map[string]ModuleRecord) (ModuleRecord, error) {
	client := e.forgeClient()
	rec := ModuleRecord{Name: m.Slug(), Path: dir, Type: ModuleForge, Source: forge.CacheKey(client.BaseURL), Version: m.Version}
	if rec.Version == "" {
		if old, ok := seed[dir]; ok && old.Type == rec.Type && old.Name == rec.Name && old.Source == rec.Source {
			rec.Version = old.Version
			return rec, nil
		}
		rec.Version = puppetfile.VersionLatest
	}
	if rec.Version == puppetfile.VersionLatest {
		v, err := e.memo.do("latest\x00"+rec.Name, func() (string, error) {
			start := time.Now()
			v, err := client.Latest(e.runCtx, rec.Name)
			e.log.Debug("resolved forge latest", "module", rec.Name, "version", v, "took", e.elapsed(start), errAttr(err))
			return v, err
		})
		if err != nil {
			return rec, err
		}
		rec.Version = v
	}
	return rec, nil
}

// placeModules builds the todo modules in parallel, then creates their slot
// entries one by one in path order: Puppet walks module dirs unsorted, so
// entry order decides which module wins a file shared through a merged mount.
// Unchanged inline modules in moved share a parent dir with a todo module;
// they are detached into temp dirs and re-placed so siblings stay sorted.
// Store links are all recreated so the order does not depend on the seed.
func (e *Engine) placeModules(ctx context.Context, slot string, pf *puppetfile.Puppetfile, recs []ModuleRecord, todo, moved []int) error {
	built := make([]string, len(recs))
	var tmps []string
	var mu sync.Mutex
	track := func(t string) {
		mu.Lock()
		tmps = append(tmps, t)
		mu.Unlock()
	}
	defer func() {
		for _, t := range tmps {
			_ = removeReadOnly(t)
		}
	}()
	err := e.eachModule(ctx, todo, func(ctx context.Context, i int) error {
		m, rec := pf.Modules[i], recs[i]
		var src string
		var err error
		if rec.Store != "" {
			src, err = e.ensureEntry(m, rec)
		} else {
			src, err = e.fillTemp(ctx, slot, m, rec, track)
		}
		if err != nil {
			return &ModuleError{Name: m.Name, Line: m.Line, Err: err}
		}
		built[i] = src
		return nil
	})
	if err != nil {
		return err
	}
	for _, i := range moved {
		m := pf.Modules[i]
		src, err := detachModule(slot, recs[i].Path, track)
		if err != nil {
			return &ModuleError{Name: m.Name, Line: m.Line, Err: err}
		}
		built[i] = src
	}
	order := slices.Concat(todo, moved)
	slices.SortFunc(order, func(a, b int) int {
		pa, pb := recs[a].Path, recs[b].Path
		return cmp.Or(strings.Compare(path.Dir(pa), path.Dir(pb)), strings.Compare(path.Base(pa), path.Base(pb)))
	})
	for _, i := range order {
		m := pf.Modules[i]
		if err := e.placeModule(slot, recs[i], built[i]); err != nil {
			return &ModuleError{Name: m.Name, Line: m.Line, Err: err}
		}
	}
	return nil
}

// detachModule moves a module tree out of its slot path into a temp dir
// inside the slot, so re-placing it is a rename and its hardlinks stay
// shared. track receives the temp dir to remove afterwards.
func detachModule(slot, rel string, track func(string)) (string, error) {
	if err := checkModulePath(slot, rel); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(slot, moduleTmpPrefix)
	if err != nil {
		return "", err
	}
	track(tmp)
	dst := filepath.Join(tmp, "m")
	return dst, os.Rename(filepath.Join(slot, filepath.FromSlash(rel)), dst)
}

// fillTemp fills the module into a temp dir inside the slot, so placing it
// is a rename. track receives the temp dir to remove afterwards.
func (e *Engine) fillTemp(ctx context.Context, slot string, m puppetfile.Module, rec ModuleRecord, track func(string)) (string, error) {
	tmp, err := os.MkdirTemp(slot, moduleTmpPrefix)
	if err != nil {
		return "", err
	}
	track(tmp)
	dst := filepath.Join(tmp, "m")
	return dst, e.fillModule(ctx, m, rec, dst)
}

// placeModule replaces the slot's module path with a link to the store entry
// or the filled temp dir src.
func (e *Engine) placeModule(slot string, rec ModuleRecord, src string) error {
	if err := removeModuleDir(slot, rec.Path); err != nil {
		return err
	}
	dst := filepath.Join(slot, filepath.FromSlash(rec.Path))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if rec.Store == "" {
		return e.rename(src, dst)
	}
	target, err := filepath.Rel(filepath.Dir(dst), src)
	if err != nil {
		return err
	}
	return e.symlink(target, dst)
}

// removeModuleDir unlinks a module tree from the slot. Files may be hardlinks
// shared with the seed; unlinking leaves the seed's copy intact. A path that
// leaves the slot or crosses a symlink is refused.
func removeModuleDir(slot, rel string) error {
	if err := checkModulePath(slot, rel); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(slot, filepath.FromSlash(rel)))
}

func checkModulePath(slot, rel string) error {
	clean := path.Clean(rel)
	if rel == "" || path.IsAbs(rel) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || clean == ".git" || strings.HasPrefix(clean, ".git/") {
		return fmt.Errorf("module path %q is outside the environment", rel)
	}
	dir := slot
	parts := strings.Split(clean, "/")
	for _, part := range parts[:len(parts)-1] {
		dir = filepath.Join(dir, part)
		fi, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("module path %q crosses a symlink", rel)
		}
	}
	return nil
}

// redactURL strips credentials so a module source can be persisted.
func redactURL(remote string) string {
	u, err := url.Parse(remote)
	if err != nil || u.User == nil {
		return remote
	}
	u.User = nil
	return u.String()
}
