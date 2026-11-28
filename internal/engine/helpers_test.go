package engine

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/IUCLabs/g10kng/internal/config"
	"go.yaml.in/yaml/v3"
)

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

// isolateGit keeps the host's git config (url rewrites, hooks) out of tests.
func isolateGit(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for k := range scrubbedGitEnv {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
}

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

type remote struct {
	t   *testing.T
	dir string
}

func newRemote(t *testing.T, files map[string]string) *remote {
	t.Helper()
	isolateGit(t)
	r := &remote{t: t, dir: filepath.Join(t.TempDir(), "control")}
	gitT(t, "", "init", "--quiet", "-b", "main", r.dir)
	r.commit(files)
	return r
}

// commit writes files (an empty value deletes the path) and commits on the
// current branch, returning the new sha.
func (r *remote) commit(files map[string]string) string {
	r.t.Helper()
	for path, body := range files {
		if body == "" {
			if err := os.RemoveAll(filepath.Join(r.dir, path)); err != nil {
				r.t.Fatal(err)
			}
		}
	}
	for path, body := range files {
		full := filepath.Join(r.dir, path)
		if body == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
	gitT(r.t, r.dir, "add", "-A")
	gitT(r.t, r.dir, "commit", "--quiet", "--allow-empty", "-m", "c")
	return gitT(r.t, r.dir, "rev-parse", "HEAD")
}

func (r *remote) checkout(args ...string) {
	r.t.Helper()
	gitT(r.t, r.dir, append([]string{"checkout", "--quiet"}, args...)...)
}

func (r *remote) sha(branch string) string {
	r.t.Helper()
	return gitT(r.t, r.dir, "rev-parse", branch)
}

type fixture struct {
	t       *testing.T
	remote  *remote
	cfg     *config.Config
	basedir string
	dataDir string
	clock   time.Time
}

func newFixture(t *testing.T, r *remote) *fixture {
	t.Helper()
	return newFixtureAt(t, r, t.TempDir())
}

func newFixtureAt(t *testing.T, r *remote, root string) *fixture {
	t.Helper()
	f := &fixture{t: t, remote: r, basedir: filepath.Join(root, "environments"), dataDir: filepath.Join(root, "data"), clock: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	t.Cleanup(func() { _ = removeReadOnly(filepath.Join(f.dataDir, storeDirName)) })
	raw := "sources:\n  control:\n    remote: " + r.dir + "\n    basedir: " + f.basedir + "\ng10kng:\n  data_dir: " + f.dataDir + "\n  workers: 4\n"
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	f.cfg = cfg
	return f
}

func (f *fixture) engine(opts ...Option) *Engine {
	e := New(f.cfg, opts...)
	e.now = func() time.Time { return f.clock }
	return e
}

func (f *fixture) deploy(e *Engine, only ...string) map[string]Result {
	f.t.Helper()
	results, err := e.Deploy(context.Background(), only)
	byEnv := map[string]Result{}
	for _, r := range results {
		byEnv[r.Env] = r
	}
	if err != nil {
		f.t.Logf("deploy error: %v", err)
	}
	return byEnv
}

func (f *fixture) mustDeploy(e *Engine, only ...string) map[string]Result {
	f.t.Helper()
	results, err := e.Deploy(context.Background(), only)
	if err != nil {
		f.t.Fatalf("deploy: %v", err)
	}
	byEnv := map[string]Result{}
	for _, r := range results {
		byEnv[r.Env] = r
	}
	return byEnv
}

func (f *fixture) envDir(env string) string      { return filepath.Join(f.dataDir, env) }
func (f *fixture) seedDir() string               { return filepath.Join(f.dataDir, SeedEnv, "control") }
func (f *fixture) cacheDir() string              { return cacheDir(f.cfg.CacheDir, f.remote.dir) }
func (f *fixture) link(env string) string        { return filepath.Join(f.basedir, env) }
func (f *fixture) slot(env string, n int) string { return slotDir(f.envDir(env), n) }

func (f *fixture) target(env string) string {
	f.t.Helper()
	return resolvedLink(f.t, f.link(env))
}

// resolvedLink returns the absolute path link names, failing on an absolute
// target since links are written relative.
func resolvedLink(t *testing.T, link string) string {
	t.Helper()
	raw, err := os.Readlink(link)
	if err != nil {
		t.Fatalf("readlink %s: %v", link, err)
	}
	if filepath.IsAbs(raw) {
		t.Errorf("%s -> %s is absolute", link, raw)
	}
	return absTarget(link, raw)
}

func (f *fixture) meta(dir string, n int) Metadata {
	f.t.Helper()
	data, err := os.ReadFile(metaPath(dir, n))
	if err != nil {
		f.t.Fatalf("metadata %s/%d: %v", dir, n, err)
	}
	var m Metadata
	if err := yaml.Unmarshal(data, &m); err != nil {
		f.t.Fatal(err)
	}
	return m
}

func (f *fixture) assertClean(dir string) {
	f.t.Helper()
	if out := gitT(f.t, dir, "status", "--porcelain", "--untracked-files=all"); out != "" {
		f.t.Errorf("git status in %s not clean:\n%s", dir, out)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func sameInode(t *testing.T, a, b string) bool {
	t.Helper()
	fa, err := os.Lstat(a)
	if err != nil {
		t.Fatal(err)
	}
	fb, err := os.Lstat(b)
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(fa, fb)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}
