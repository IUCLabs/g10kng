package engine

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/IUCLabs/g10kng/internal/gitauth"
)

// fakeGit puts a script named git first on PATH.
func fakeGit(t *testing.T, body string) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func waitFor(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !exists(path) {
		if time.Now().After(deadline) {
			t.Fatalf("%s never appeared", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCancelledGitGetsSIGTERM(t *testing.T) {
	dir := t.TempDir()
	started, marker := filepath.Join(dir, "started"), filepath.Join(dir, "term")
	t.Setenv("STARTED", started)
	t.Setenv("MARKER", marker)
	fakeGit(t, `trap 'echo term > "$MARKER"; exit 143' TERM
echo up > "$STARTED"
while :; do sleep 0.05; done
`)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := runGit(ctx, "", "fetch")
		done <- err
	}()
	waitFor(t, started)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled git reported success")
		}
	case <-time.After(gitWaitDelay):
		t.Fatal("cancelled git did not exit before the wait delay")
	}
	if !exists(marker) {
		t.Error("git was not sent SIGTERM")
	}
}

func TestSyncKeepsRemoteOffArgv(t *testing.T) {
	r := newRemote(t, baseFiles)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "argv")
	t.Setenv("ARGV_LOG", log)
	fakeGit(t, `printf '%s\n' "$*" >> "$ARGV_LOG"
exec `+real+` "$@"
`)

	c := &cache{dir: filepath.Join(t.TempDir(), "c.git"), remote: r.dir}
	st, err := c.sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.branches["main"] != r.sha("main") {
		t.Errorf("state = %+v", st)
	}
	argv := readFile(t, log)
	if !strings.Contains(argv, "fetch") || !strings.Contains(argv, "ls-remote") {
		t.Fatalf("argv log missing remote commands:\n%s", argv)
	}
	if strings.Contains(argv, r.dir) {
		t.Errorf("remote URL on argv:\n%s", argv)
	}
}

func TestRemoteConfigMovesHTTPCredentialsToHeader(t *testing.T) {
	cfg := remoteConfig("https://user:s3cret@git.example.com/puppet.git")
	want := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("user:s3cret"))
	if len(cfg) != 3 || cfg[0] != [2]string{"remote.origin.url", "https://git.example.com/puppet.git"} || cfg[1] != [2]string{"http.extraHeader", want} || cfg[2] != [2]string{"http.followRedirects", "false"} {
		t.Errorf("remoteConfig = %q", cfg)
	}
	for _, remote := range []string{"https://git.example.com/puppet.git", "https://git@git.example.com/puppet.git", "ssh://git@git.example.com/puppet.git", "/srv/puppet.git"} {
		if cfg := remoteConfig(remote); len(cfg) != 1 || cfg[0][1] != remote {
			t.Errorf("remoteConfig(%q) = %q", remote, cfg)
		}
	}
}

func TestSyncPersistsNoRemoteURL(t *testing.T) {
	r := newRemote(t, baseFiles)
	c := &cache{dir: filepath.Join(t.TempDir(), "c.git"), remote: r.dir}
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, "", "init", "--bare", "--quiet", c.dir)
	gitT(t, "", "--git-dir="+c.dir, "config", "remote.origin.url", r.dir)

	st, err := c.sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.defaultBranch != "main" || st.branches["main"] != r.sha("main") {
		t.Errorf("state = %+v", st)
	}
	if cfg := readFile(t, filepath.Join(c.dir, "config")); strings.Contains(cfg, r.dir) {
		t.Errorf("cache config holds the remote URL:\n%s", cfg)
	}
}

func TestSyncErrorOmitsRemoteURL(t *testing.T) {
	isolateGit(t)
	secret := filepath.Join(t.TempDir(), "user:s3cret@missing")
	c := &cache{dir: filepath.Join(t.TempDir(), "c.git"), remote: secret}
	_, err := c.sync(context.Background())
	if err == nil {
		t.Fatal("sync of a missing remote succeeded")
	}
	if strings.Contains(err.Error(), "s3cret") {
		t.Errorf("error leaks the remote: %v", err)
	}
}

func TestCacheDirDropsCredentials(t *testing.T) {
	a := cacheDir("/c", "https://user:s3cret@git.example.com/puppet.git")
	b := cacheDir("/c", "https://git.example.com/puppet.git")
	if a != b || strings.Contains(a, "s3cret") {
		t.Errorf("cacheDir = %q, want %q", a, b)
	}
}

func credentialHelper(t *testing.T, password string) (helper, calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	helper = filepath.Join(dir, "helper")
	body := "#!/bin/sh\necho call >> " + calls + "\necho username=bot\necho password=" + password + "\n"
	if err := os.WriteFile(helper, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return helper, calls
}

func TestGitErrorRedactsMatchedCredentials(t *testing.T) {
	helper, _ := credentialHelper(t, "tok3n")
	fakeGit(t, `env | grep GIT_CONFIG_VALUE >&2
echo "fatal: token tok3n rejected" >&2
exit 128
`)
	c := &cache{
		dir:    filepath.Join(t.TempDir(), "c.git"),
		remote: "https://git.example.com/team/r.git",
		auth:   gitauth.New([]gitauth.Rule{{Match: "https://git.example.com/", Helper: []string{helper}}}),
	}
	_, err := c.gitRemote(context.Background(), "ls-remote", "origin")
	if err == nil {
		t.Fatal("failing git succeeded")
	}
	b64 := base64.StdEncoding.EncodeToString([]byte("bot:tok3n"))
	if msg := err.Error(); strings.Contains(msg, "tok3n") || strings.Contains(msg, b64) || !strings.Contains(msg, "<redacted>") {
		t.Errorf("error leaks credentials or redacts nothing: %v", err)
	}
}

func TestRemoteConfigFromCredentialsRule(t *testing.T) {
	helper, calls := credentialHelper(t, "tok3n")
	auth := gitauth.New([]gitauth.Rule{{Match: "https://git.example.com/", Helper: []string{helper}}})
	ctx := context.Background()

	c := &cache{remote: "https://git.example.com/team/r.git", auth: auth}
	cfg, _, err := c.remoteConfig(ctx)
	want := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("bot:tok3n"))
	if err != nil || len(cfg) != 3 || cfg[0][1] != c.remote || cfg[1] != [2]string{"http.extraHeader", want} || cfg[2] != [2]string{"http.followRedirects", "false"} {
		t.Fatalf("rule remote: cfg = %q err = %v", cfg, err)
	}

	c = &cache{remote: "https://git@git.example.com/team/r.git", auth: auth}
	cfg, _, err = c.remoteConfig(ctx)
	if err != nil || len(cfg) != 3 || cfg[0][1] != "https://git.example.com/team/r.git" || cfg[1] != [2]string{"http.extraHeader", want} {
		t.Fatalf("username-only remote: cfg = %q err = %v", cfg, err)
	}

	c = &cache{remote: "https://u:embedded@git.example.com/team/r.git", auth: auth}
	cfg, _, err = c.remoteConfig(ctx)
	want = "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("u:embedded"))
	if err != nil || len(cfg) != 3 || cfg[1][1] != want {
		t.Fatalf("embedded remote: cfg = %q err = %v", cfg, err)
	}
	if n := strings.Count(readFile(t, calls), "call"); n != 2 {
		t.Errorf("helper ran %d times, want twice: URL credentials must win over a rule", n)
	}
}

func TestCredentialsErrorFailsFetch(t *testing.T) {
	isolateGit(t)
	c := &cache{
		dir:    filepath.Join(t.TempDir(), "c.git"),
		remote: "https://git.example.com/team/r.git",
		auth:   gitauth.New([]gitauth.Rule{{Match: "https://git.example.com/", Helper: []string{"/nonexistent/helper"}}}),
	}
	_, err := c.sync(context.Background())
	if err == nil || !strings.Contains(err.Error(), "credentials for https://git.example.com/team/r.git: credential helper") {
		t.Errorf("err = %v", err)
	}
}

func TestGitErrorRedactsBareAndDecodedSecrets(t *testing.T) {
	helper, _ := credentialHelper(t, "tok3n")
	auth := gitauth.New([]gitauth.Rule{{Match: "https://git.example.com/", Helper: []string{helper}}})
	for remote, leaks := range map[string][]string{
		"https://git.example.com/team/r.git":           {"tok3n", base64.StdEncoding.EncodeToString([]byte("bot:tok3n"))},
		"https://u:p%40ssw0rd@git.example.com/t/r.git": {"p@ssw0rd", "p%40ssw0rd", base64.StdEncoding.EncodeToString([]byte("u:p@ssw0rd"))},
	} {
		fakeGit(t, "echo 'fatal: "+strings.Join(leaks, " ")+"' >&2\nexit 128\n")
		c := &cache{dir: filepath.Join(t.TempDir(), "c.git"), remote: remote, auth: auth}
		_, err := c.gitRemote(context.Background(), "ls-remote", "origin")
		if err == nil {
			t.Fatalf("%s: failing git succeeded", remote)
		}
		for _, leak := range leaks {
			if strings.Contains(err.Error(), leak) {
				t.Errorf("%s: error leaks %q: %v", remote, leak, err)
			}
		}
	}
}

// The redirect target serves the repository, so a git that followed the
// redirect would go on to POST upload-pack there with the credential header.
func TestCredentialedFetchRefusesRedirect(t *testing.T) {
	r := newRemote(t, baseFiles)
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	helper, _ := credentialHelper(t, "tok3n")
	backend := &cgi.Handler{
		Path: gitPath,
		Args: []string{"http-backend"},
		Env:  []string{"GIT_PROJECT_ROOT=" + filepath.Dir(r.dir), "GIT_HTTP_EXPORT_ALL=1"},
	}
	var mu sync.Mutex
	var leaked []string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if auth := req.Header.Get("Authorization"); auth != "" {
			mu.Lock()
			leaked = append(leaked, req.Method+" "+req.URL.Path)
			mu.Unlock()
		}
		backend.ServeHTTP(w, req)
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, target.URL+req.URL.RequestURI(), http.StatusMovedPermanently)
	}))
	defer origin.Close()

	path := "/" + filepath.Base(r.dir)
	for _, remote := range []string{origin.URL + path, strings.Replace(origin.URL, "http://", "http://u:embedded@", 1) + path} {
		c := &cache{
			dir:    filepath.Join(t.TempDir(), "c.git"),
			remote: remote,
			auth:   gitauth.New([]gitauth.Rule{{Match: origin.URL + "/", Helper: []string{helper}}}),
		}
		if _, err := c.sync(context.Background()); err == nil || !strings.Contains(err.Error(), "remote redirected") {
			t.Errorf("%s: err = %v, want a redirect error", remote, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(leaked) > 0 {
		t.Errorf("redirect target received Authorization on %q", leaked)
	}
}
