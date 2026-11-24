package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/IUCLabs/g10kng/internal/config"
)

// Repository-location variables would redirect every git call away from the
// cache or slot it targets.
var scrubbedGitEnv = map[string]bool{
	"GIT_DIR":                          true,
	"GIT_WORK_TREE":                    true,
	"GIT_INDEX_FILE":                   true,
	"GIT_OBJECT_DIRECTORY":             true,
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
	"GIT_COMMON_DIR":                   true,
	"GIT_NAMESPACE":                    true,
	"GIT_PREFIX":                       true,
}

func gitEnv() []string {
	env := []string{"GIT_TERMINAL_PROMPT=0"}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if !scrubbedGitEnv[k] {
			env = append(env, kv)
		}
	}
	return env
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	return runGitRedacted(ctx, dir, "", args...)
}

// runGitRedacted replaces secret in git's stderr so a remote URL carrying
// credentials never reaches an error message.
func runGitRedacted(ctx context.Context, dir, secret string, args ...string) (string, error) {
	return runGitEnv(ctx, dir, secret, nil, args...)
}

func runGitEnv(ctx context.Context, dir, secret string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(gitEnv(), env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := stderr.String()
		if secret != "" {
			msg = strings.ReplaceAll(msg, secret, "<remote>")
		}
		return "", fmt.Errorf("git %s: %w: %s", gitSubcommand(args), err, strings.TrimSpace(msg))
	}
	return stdout.String(), nil
}

// gitSubcommand names the command for errors without echoing arguments, which
// can carry credentials embedded in remote URLs.
func gitSubcommand(args []string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a
		}
	}
	return ""
}

// cache is the bare repository for one remote. Its mutex serialises fetches
// and worktree creation, which both rewrite shared repository metadata.
type cache struct {
	dir    string
	remote string
	mu     sync.Mutex
}

// Worktrees share this config. trustctime=false lets a slot reuse the seed's
// index: hardlinking bumps ctime on the shared inode, everything else matches.
// No remote is configured: the URL is passed per fetch so it never lands on
// disk.
var cacheSettings = [][2]string{
	{"core.trustctime", "false"},
	{"core.untrackedCache", "false"},
	{"core.splitIndex", "false"},
	{"gc.autoDetach", "false"},
}

func cacheDir(cachedir, remote string) string {
	if u, err := url.Parse(remote); err == nil && u.User != nil {
		u.User = nil
		remote = u.String()
	}
	return filepath.Join(cachedir, config.SanitizeEnvName(remote)+".git")
}

func (c *cache) git(ctx context.Context, args ...string) (string, error) {
	return runGitRedacted(ctx, "", c.remote, append([]string{"--git-dir=" + c.dir}, args...)...)
}

type remoteState struct {
	branches      map[string]string
	defaultBranch string
}

// prepare creates the bare repository if needed and enforces its settings.
// The caller holds c.mu.
func (c *cache) prepare(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(c.dir, "HEAD")); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(c.dir, 0o755); err != nil {
			return err
		}
		if _, err := runGit(ctx, "", "init", "--bare", "--quiet", c.dir); err != nil {
			return err
		}
	}
	for _, kv := range cacheSettings {
		if _, err := c.git(ctx, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}
	if _, err := c.git(ctx, "config", "--get-regexp", `^remote\.origin\.`); err == nil {
		if _, err := c.git(ctx, "config", "--remove-section", "remote.origin"); err != nil {
			return err
		}
	}
	return nil
}

// fetch updates the given refspecs and returns the remote's default branch.
// The caller holds c.mu.
func (c *cache) fetch(ctx context.Context, refspecs ...string) (string, error) {
	if err := c.prepare(ctx); err != nil {
		return "", err
	}
	if _, err := c.git(ctx, append([]string{"fetch", "--prune", "--no-tags", "--quiet", "--", c.remote}, refspecs...)...); err != nil {
		return "", err
	}
	out, err := c.git(ctx, "ls-remote", "--symref", "--", c.remote, "HEAD")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		if ref, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok {
			branch, _, _ := strings.Cut(ref, "\t")
			return branch, nil
		}
	}
	return "", nil
}

func (c *cache) sync(ctx context.Context) (remoteState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var st remoteState
	var err error
	if st.defaultBranch, err = c.fetch(ctx, "+refs/heads/*:refs/heads/*"); err != nil {
		return st, err
	}
	out, err := c.git(ctx, "for-each-ref", "--format=%(refname:lstrip=2) %(objectname)", "refs/heads/")
	if err != nil {
		return st, err
	}
	st.branches = map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if name, sha, ok := strings.Cut(line, " "); ok {
			st.branches[name] = sha
		}
	}
	return st, nil
}

func (c *cache) addWorktree(ctx context.Context, dir, sha string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.git(ctx, "worktree", "add", "--no-checkout", "--detach", "--quiet", dir, sha)
	return err
}

func (c *cache) pruneWorktrees(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := os.Stat(filepath.Join(c.dir, "HEAD")); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	_, err := c.git(ctx, "worktree", "prune")
	return err
}

// worktreeGitDir resolves the per-worktree admin dir from the slot's .git file.
func worktreeGitDir(slotDir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(slotDir, ".git"))
	if err != nil {
		return "", err
	}
	dir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir: ")
	if !ok {
		return "", fmt.Errorf("%s/.git is not a worktree link", slotDir)
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(slotDir, dir)
	}
	return dir, nil
}

// syncModule fetches every branch and tag of a module repository and returns
// its default branch.
func (c *cache) syncModule(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fetch(ctx, "+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*")
}

// fetchCommit asks the remote for one commit no branch or tag reaches.
func (c *cache) fetchCommit(ctx context.Context, sha string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, err := c.git(ctx, "fetch", "--no-tags", "--quiet", "--", c.remote, sha)
	return err
}

// commit resolves rev to a commit sha, or "" when the cache lacks it.
func (c *cache) commit(ctx context.Context, rev string) string {
	out, err := c.git(ctx, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// export writes the tree of sha into dst through a throwaway index, so the
// module gets fresh files and no git metadata.
func (c *cache) export(ctx context.Context, sha, dst string) error {
	tmp, err := os.MkdirTemp(filepath.Dir(c.dir), ".export-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	_, err = runGitEnv(ctx, "", c.remote, []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")},
		"--git-dir="+c.dir, "--work-tree="+dst, "read-tree", "--reset", "-u", sha)
	return err
}

// file reads path at sha from the cache; a missing path is fs.ErrNotExist.
func (c *cache) file(ctx context.Context, sha, path string) ([]byte, error) {
	spec := sha + ":" + path
	if _, err := c.git(ctx, "cat-file", "-e", spec); err != nil {
		return nil, fs.ErrNotExist
	}
	out, err := c.git(ctx, "cat-file", "blob", spec)
	return []byte(out), err
}
