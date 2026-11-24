package engine

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	if len(cfg) != 2 || cfg[0] != [2]string{"remote.origin.url", "https://git.example.com/puppet.git"} || cfg[1] != [2]string{"http.extraHeader", want} {
		t.Errorf("remoteConfig = %q", cfg)
	}
	for _, remote := range []string{"https://git.example.com/puppet.git", "ssh://git@git.example.com/puppet.git", "/srv/puppet.git"} {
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
