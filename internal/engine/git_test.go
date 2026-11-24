package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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
