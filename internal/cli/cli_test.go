package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/IUCLabs/g10kng/internal/config"
)

func run(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewRootCmd("1.2.3")
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func runSplit(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	cmd := NewRootCmd("1.2.3")
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "r10k.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestVersion(t *testing.T) {
	out, err := run(t, "--version")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "1.2.3") {
		t.Errorf("version output = %q", out)
	}
}

func TestConfigFlagDefault(t *testing.T) {
	f := NewRootCmd("dev").PersistentFlags().Lookup("config")
	if f == nil || f.DefValue != config.DefaultPath {
		t.Fatalf("--config default = %v, want %s", f, config.DefaultPath)
	}
}

func TestInvalidConfigFailsEverySubcommand(t *testing.T) {
	bad := writeConfig(t, "cachedir: /x\n")
	for _, sub := range []string{"deploy", "status", "gc"} {
		if _, err := run(t, sub, "--config", bad); err == nil || !strings.Contains(err.Error(), "source") {
			t.Errorf("%s: err = %v, want config error", sub, err)
		}
	}
}

func TestPositionalArgsRejected(t *testing.T) {
	good := writeConfig(t, "sources:\n  p:\n    remote: r\n")
	for _, sub := range []string{"status", "gc"} {
		if _, err := run(t, sub, "extra", "--config", good); err == nil {
			t.Errorf("%s accepted positional args", sub)
		}
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestDeployAndStatus(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := t.TempDir()
	repo := filepath.Join(root, "control")
	git(t, "", "init", "--quiet", "-b", "production", repo)
	if err := os.WriteFile(filepath.Join(repo, "environment.conf"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "--quiet", "-m", "init")
	git(t, repo, "branch", "feature/x")
	cfg := writeConfig(t, "sources:\n  puppet:\n    remote: "+repo+"\n    basedir: "+root+"/envs\ng10kng:\n  data_dir: "+root+"/data\n")

	out, err := run(t, "deploy", "--config", cfg, "feature_x")
	if err != nil {
		t.Fatalf("deploy: %v\n%s", err, out)
	}
	if !regexp.MustCompile(`feature_x\s+deployed\s+1\s`).MatchString(out) {
		t.Errorf("deploy output:\n%s", out)
	}
	if _, err := os.Lstat(filepath.Join(root, "envs", "production")); err == nil {
		t.Error("deploying one env linked another")
	}

	if _, err := run(t, "deploy", "--config", cfg, "missing"); err == nil {
		t.Error("unknown env did not fail")
	}

	out, err = run(t, "status", "--config", cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`feature_x\s+1\s+[0-9a-f]{12}\s+current\s+` + regexp.QuoteMeta(root+"/data/feature_x/1")).MatchString(out) {
		t.Errorf("status output:\n%s", out)
	}
	if !strings.Contains(out, "seed/puppet") {
		t.Errorf("status missing seed:\n%s", out)
	}
}

func TestDeployRunsHooksAndGCCollects(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := t.TempDir()
	repo := filepath.Join(root, "control")
	git(t, "", "init", "--quiet", "-b", "production", repo)
	commit := func(body string) {
		if err := os.WriteFile(filepath.Join(repo, "environment.conf"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, repo, "add", "-A")
		git(t, repo, "commit", "--quiet", "-m", body)
	}
	commit("a\n")
	cfg := writeConfig(t, "sources:\n  puppet:\n    remote: "+repo+"\n    basedir: "+root+"/envs\n"+
		"g10kng:\n  data_dir: "+root+"/data\n  retired_retention: 1ns\n"+
		"  post_hooks:\n    - {name: mark, command: [touch, \"{{slot_dir}}/.hooked\"]}\n")

	if out, err := run(t, "deploy", "--config", cfg); err != nil {
		t.Fatalf("deploy: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(root, "envs", "production", ".hooked")); err != nil {
		t.Errorf("post hook did not run: %v", err)
	}
	commit("b\n")
	out, err := run(t, "deploy", "--no-gc", "--config", cfg)
	if err != nil {
		t.Fatalf("deploy: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(root, "data", "production", "1")); err != nil {
		t.Fatalf("--no-gc removed the retired slot: %v", err)
	}
	out, err = run(t, "gc", "--config", cfg)
	if err != nil {
		t.Fatalf("gc: %v\n%s", err, out)
	}
	if !regexp.MustCompile(`(?m)^TYPE\s+NAME\s+SLOT\s+SHA\n(.*\n)*slot\s+production\s+1\s+[0-9a-f]{12}\n`).MatchString(out) {
		t.Errorf("gc output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(root, "data", "production", "1")); err == nil {
		t.Error("gc kept the expired retired slot")
	}
	if _, err := os.Stat(filepath.Join(root, "envs", "production", "environment.conf")); err != nil {
		t.Errorf("current slot damaged: %v", err)
	}
}

func controlConfig(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := t.TempDir()
	repo := filepath.Join(root, "control")
	git(t, "", "init", "--quiet", "-b", "production", repo)
	if err := os.WriteFile(filepath.Join(repo, "environment.conf"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "--quiet", "-m", "init")
	git(t, repo, "branch", "broken")
	return writeConfig(t, "sources:\n  puppet:\n    remote: "+repo+"\n    basedir: "+root+"/envs\ng10kng:\n  data_dir: "+root+"/data\n"+
		"  post_hooks:\n    - {name: check, command: [sh, -c, 'test \"$G10KNG_ENV\" != broken || { echo bad; exit 1; }']}\n")
}

func TestDeployOutputStreams(t *testing.T) {
	cfg := controlConfig(t)
	stdout, stderr, err := runSplit(t, "deploy", "--config", cfg)
	if err == nil || err.Error() != "1 of 2 environments failed: broken" {
		t.Fatalf("err = %v", err)
	}
	if !regexp.MustCompile(`^ENV\s+ACTION\s+SLOT\s+SHA\n`).MatchString(stdout) || !regexp.MustCompile(`(?m)^production\s+deployed\s+1\s+[0-9a-f]{12}$`).MatchString(stdout) {
		t.Errorf("stdout:\n%s", stdout)
	}
	if strings.Contains(stdout, "level=") {
		t.Errorf("logs on stdout:\n%s", stdout)
	}
	for _, want := range []string{`msg="deploy started"`, `msg="deploy finished" deployed=1`, "\n  | bad\n"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
}

func TestQuietSuppressesTableAndInfo(t *testing.T) {
	cfg := controlConfig(t)
	stdout, stderr, err := runSplit(t, "deploy", "-q", "--config", cfg)
	if err == nil {
		t.Fatal("broken env deployed")
	}
	if stdout != "" {
		t.Errorf("quiet printed a table:\n%s", stdout)
	}
	if strings.Contains(stderr, "level=INFO") || !strings.Contains(stderr, `level=ERROR msg="hook failed"`) {
		t.Errorf("quiet stderr:\n%s", stderr)
	}
	stdout, _, err = runSplit(t, "status", "-q", "--config", cfg)
	if err != nil || !strings.HasPrefix(stdout, "ENV") {
		t.Errorf("quiet status = %q, %v", stdout, err)
	}
}

func TestJSONLogFormat(t *testing.T) {
	cfg := controlConfig(t)
	_, stderr, _ := runSplit(t, "deploy", "--log-format", "json", "--config", cfg)
	var sawOutput bool
	for _, line := range strings.Split(strings.TrimSpace(stderr), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("not JSON: %q", line)
		}
		if rec["output"] == "bad\n" {
			sawOutput = true
		}
	}
	if !sawOutput {
		t.Errorf("hook output missing:\n%s", stderr)
	}
}

func TestVerboseLogsDebug(t *testing.T) {
	cfg := controlConfig(t)
	_, stderr, _ := runSplit(t, "deploy", "-v", "--config", cfg, "production")
	if !strings.Contains(stderr, `level=DEBUG msg="hook ran" env=production`) {
		t.Errorf("verbose stderr:\n%s", stderr)
	}
}

func TestLogFlagValidation(t *testing.T) {
	cfg := controlConfig(t)
	if _, _, err := runSplit(t, "status", "--log-format", "yaml", "--config", cfg); err == nil || !strings.Contains(err.Error(), "log format") {
		t.Errorf("bad format err = %v", err)
	}
	if _, _, err := runSplit(t, "status", "-v", "-q", "--config", cfg); err == nil {
		t.Error("-v and -q accepted together")
	}
}
