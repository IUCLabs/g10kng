package cli

import (
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/IUCLabs/g10kng/internal/gitauth/githubtest"
)

// gitHTTPServer serves bare repos under root through git http-backend and
// only answers requests carrying the given Basic credentials.
func gitHTTPServer(t *testing.T, root, user, pass string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	out, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatal(err)
	}
	backend := filepath.Join(strings.TrimSpace(string(out)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Skipf("git http-backend unavailable: %v", err)
	}
	cgiHandler := &cgi.Handler{Path: backend, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}}
	var rejected atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != user || p != pass {
			rejected.Add(1)
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		cgiHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &rejected
}

func bareRepo(t *testing.T, root, name string, files map[string]string) {
	t.Helper()
	work := filepath.Join(t.TempDir(), "work")
	git(t, "", "init", "--quiet", "-b", "production", work)
	for path, body := range files {
		if err := os.WriteFile(filepath.Join(work, path), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, work, "add", "-A")
	git(t, work, "commit", "--quiet", "-m", "init")
	git(t, "", "clone", "--quiet", "--bare", work, filepath.Join(root, name))
}

func TestDeployWithGitHubAppToken(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, k := range []string{"http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, "")
	}
	gh := githubtest.New(t)
	gh.Installations["o/control"] = 77
	gh.Installations["o/mod"] = 77
	token := gh.TokenFor(77, 1)

	repos := t.TempDir()
	srv, rejected := gitHTTPServer(t, repos, "x-access-token", token)
	bareRepo(t, repos, "o/mod.git", map[string]string{"init.pp": "class mod {}\n"})
	bareRepo(t, repos, "o/control.git", map[string]string{
		"environment.conf": "x\n",
		"Puppetfile":       "mod 'mod', :git => '" + srv.URL + "/o/mod.git'\n",
	})

	root := t.TempDir()
	base := "sources:\n  puppet:\n    remote: " + srv.URL + "/o/control.git\n    basedir: " + root + "/envs\n" +
		"g10kng:\n  data_dir: " + root + "/data\n  module_mode: inline\n"

	if out, err := run(t, "deploy", "--config", writeConfig(t, base)); err == nil || rejected.Load() == 0 {
		t.Fatalf("deploy without credentials was not rejected (err=%v)\n%s", err, out)
	}

	cfg := writeConfig(t, base+"  credentials:\n    - match: "+srv.URL+"/o/\n      github_app:\n"+
		"        app_id: 1234\n        private_key_file: "+githubtest.KeyFile(t)+"\n        api_url: "+gh.URL+"\n")
	out, err := run(t, "deploy", "--config", cfg)
	if err != nil {
		t.Fatalf("deploy: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(root, "envs", "production", "modules", "mod", "init.pp")); err != nil {
		t.Errorf("git module missing from the environment: %v\n%s", err, out)
	}
	if gh.Lookups() != 2 || gh.Mints(77) != 1 {
		t.Errorf("lookups = %d mints = %d, want 2 and 1", gh.Lookups(), gh.Mints(77))
	}
	if strings.Contains(out, token) {
		t.Errorf("token in output:\n%s", out)
	}
	err = filepath.Walk(root, func(path string, fi os.FileInfo, err error) error {
		if err != nil || !fi.Mode().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		if err == nil && strings.Contains(string(data), token) {
			t.Errorf("token written to %s", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
