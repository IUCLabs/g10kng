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
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv()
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

func (c *cache) sync(ctx context.Context) (remoteState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var st remoteState
	if _, err := os.Stat(filepath.Join(c.dir, "HEAD")); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(c.dir, 0o755); err != nil {
			return st, err
		}
		if _, err := runGit(ctx, "", "init", "--bare", "--quiet", c.dir); err != nil {
			return st, err
		}
	}
	for _, kv := range cacheSettings {
		if _, err := c.git(ctx, "config", kv[0], kv[1]); err != nil {
			return st, err
		}
	}
	if _, err := c.git(ctx, "config", "--get-regexp", `^remote\.origin\.`); err == nil {
		if _, err := c.git(ctx, "config", "--remove-section", "remote.origin"); err != nil {
			return st, err
		}
	}
	if _, err := c.git(ctx, "fetch", "--prune", "--no-tags", "--quiet", "--", c.remote, "+refs/heads/*:refs/heads/*"); err != nil {
		return st, err
	}
	out, err := c.git(ctx, "ls-remote", "--symref", "--", c.remote, "HEAD")
	if err != nil {
		return st, err
	}
	for _, line := range strings.Split(out, "\n") {
		if ref, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok {
			st.defaultBranch, _, _ = strings.Cut(ref, "\t")
		}
	}
	out, err = c.git(ctx, "for-each-ref", "--format=%(refname:lstrip=2) %(objectname)", "refs/heads/")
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
