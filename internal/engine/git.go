package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/IUCLabs/g10kng/internal/config"
	"github.com/IUCLabs/g10kng/internal/gitauth"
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

// gitEnv passes config through GIT_CONFIG_* so values such as the remote URL
// stay off argv and off disk; any inherited GIT_CONFIG_* list is replaced.
func gitEnv(config [][2]string) []string {
	env := []string{"GIT_TERMINAL_PROMPT=0"}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if scrubbedGitEnv[k] {
			continue
		}
		if len(config) > 0 && (k == "GIT_CONFIG_COUNT" || strings.HasPrefix(k, "GIT_CONFIG_KEY_") || strings.HasPrefix(k, "GIT_CONFIG_VALUE_")) {
			continue
		}
		env = append(env, kv)
	}
	if len(config) > 0 {
		env = append(env, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(config)))
		for i, kv := range config {
			env = append(env, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, kv[1]))
		}
	}
	return env
}

// gitWaitDelay bounds how long a cancelled git gets to remove its lockfiles
// after SIGTERM before it is killed.
var gitWaitDelay = 10 * time.Second

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	return execGit(ctx, dir, nil, nil, args...)
}

// execGit replaces secrets in git's stderr so a remote URL or token never
// reaches an error message.
func execGit(ctx context.Context, dir string, secrets []string, config [][2]string, args ...string) (string, error) {
	return execGitEnv(ctx, dir, secrets, config, nil, args...)
}

func execGitEnv(ctx context.Context, dir string, secrets []string, config [][2]string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(gitEnv(config), env...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = gitWaitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := stderr.String()
		for _, secret := range secrets {
			if secret != "" {
				msg = strings.ReplaceAll(msg, secret, "<redacted>")
			}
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
	auth   *gitauth.Provider
	mu     sync.Mutex
}

// Worktrees share this config. trustctime=false lets a slot reuse the seed's
// index: hardlinking bumps ctime on the shared inode, everything else matches.
// No remote is configured on disk: origin is defined per command through the
// environment.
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
	return execGit(ctx, "", []string{c.remote}, nil, append([]string{"--git-dir=" + c.dir}, args...)...)
}

// gitRemote runs a command that talks to origin. HTTP credentials go in a
// header because git hands the URL to its remote helper on argv.
func (c *cache) gitRemote(ctx context.Context, args ...string) (string, error) {
	cfg, secrets, err := c.remoteConfig(ctx)
	if err != nil {
		return "", err
	}
	out, err := execGit(ctx, "", secrets, cfg, append([]string{"--git-dir=" + c.dir}, args...)...)
	if err != nil && len(cfg) > 1 && redirectStatus.MatchString(err.Error()) {
		return "", fmt.Errorf("%w (remote redirected; credentials are not sent across redirects, use the canonical URL)", err)
	}
	return out, err
}

var redirectStatus = regexp.MustCompile(`returned error: 3\d\d\b`)

// remoteConfig prefers a password embedded in the URL and otherwise asks the
// configured credentials rules; it returns the values to redact from errors.
func (c *cache) remoteConfig(ctx context.Context) ([][2]string, []string, error) {
	cfg := remoteConfig(c.remote)
	secrets := []string{c.remote}
	if len(cfg) > 1 {
		u, _ := url.Parse(c.remote)
		pass, _ := u.User.Password()
		_, rawPass, _ := strings.Cut(u.User.String(), ":")
		return cfg, append(secrets, append(authSecrets(u.User.Username(), pass), rawPass)...), nil
	}
	user, pass, ok, err := c.auth.Credentials(ctx, c.remote)
	if err != nil {
		return nil, nil, fmt.Errorf("credentials for %s: %w", redactURL(c.remote), err)
	}
	if !ok {
		return cfg, secrets, nil
	}
	return credentialConfig(stripUser(c.remote), basicAuthHeader(user, pass)), append(secrets, authSecrets(user, pass)...), nil
}

// credentialConfig disables redirects because git sends http.extraHeader to
// whatever host a redirect names.
func credentialConfig(remote, header string) [][2]string {
	return [][2]string{
		{"remote.origin.url", remote},
		{"http.extraHeader", header},
		{"http.followRedirects", "false"},
	}
}

// authSecrets are the forms a Basic credential can take in git's stderr: the
// header, its bare base64 value and the password.
func authSecrets(user, pass string) []string {
	b64 := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
	return []string{"Authorization: Basic " + b64, b64, pass}
}

// remoteConfig moves a password embedded in an http(s) URL into a header; a
// username alone is left for a credentials rule.
func remoteConfig(remote string) [][2]string {
	u, err := url.Parse(remote)
	if err != nil || u.User == nil || (u.Scheme != "http" && u.Scheme != "https") {
		return [][2]string{{"remote.origin.url", remote}}
	}
	pass, ok := u.User.Password()
	if !ok {
		return [][2]string{{"remote.origin.url", remote}}
	}
	header := basicAuthHeader(u.User.Username(), pass)
	u.User = nil
	return credentialConfig(u.String(), header)
}

func stripUser(remote string) string {
	u, err := url.Parse(remote)
	if err != nil || u.User == nil {
		return remote
	}
	u.User = nil
	return u.String()
}

func basicAuthHeader(user, pass string) string {
	return "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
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
	if _, err := c.gitRemote(ctx, append([]string{"fetch", "--prune", "--no-tags", "--quiet", "origin"}, refspecs...)...); err != nil {
		return "", err
	}
	out, err := c.gitRemote(ctx, "ls-remote", "--symref", "origin", "HEAD")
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
	_, err := c.gitRemote(ctx, "fetch", "--no-tags", "--quiet", "origin", sha)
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

const exportTmpPrefix = ".export-"

// export writes the tree of sha into dst through a throwaway index, so the
// module gets fresh files and no git metadata.
func (c *cache) export(ctx context.Context, sha, dst string) error {
	tmp, err := os.MkdirTemp(filepath.Dir(c.dir), exportTmpPrefix+"*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	_, err = execGitEnv(ctx, "", []string{c.remote}, nil, []string{"GIT_INDEX_FILE=" + filepath.Join(tmp, "index")},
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
