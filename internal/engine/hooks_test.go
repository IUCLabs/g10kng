package engine

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/IUCLabs/g10kng/internal/config"
	"github.com/IUCLabs/g10kng/internal/logging"
)

func hook(name string, timeout time.Duration, argv ...string) config.Hook {
	return config.Hook{Name: name, Command: argv, Timeout: timeout}
}

func shHook(name, script string, args ...string) config.Hook {
	return hook(name, time.Minute, append([]string{"sh", "-c", script, "sh"}, args...)...)
}

func hookEngine(f *fixture, opts ...Option) *Engine {
	return f.engine(append([]Option{WithPreHooks(), WithModules(), WithPostHooks()}, opts...)...)
}

func TestHooksRunAroundModulesAndNeverInSeed(t *testing.T) {
	bind := newModuleRepo(t, map[string]string{"manifests/init.pp": "class bind {}\n"})
	f, _ := moduleFixture(t, config.ModuleModeStore, "")
	f.branch("feature", "mod 'bind', :git => '"+bind.dir+"'\n")
	log := filepath.Join(t.TempDir(), "hooks.log")
	probe := `test -e modules/bind/manifests/init.pp && m=with || m=without; echo "$G10KNG_ENV $2 $m" >> "$1"`
	f.cfg.G10kng.PreHooks = []config.Hook{shHook("pre", probe, log, "pre")}
	f.cfg.G10kng.PostHooks = []config.Hook{shHook("post1", probe, log, "post1"), shHook("post2", probe, log, "post2")}
	f.mustDeploy(hookEngine(f))

	var feature, other []string
	for _, line := range strings.Split(strings.TrimSpace(readFile(t, log)), "\n") {
		if env, rest, _ := strings.Cut(line, " "); env == "feature" {
			feature = append(feature, rest)
		} else {
			other = append(other, line)
		}
	}
	if got, want := strings.Join(feature, "|"), "pre without|post1 with|post2 with"; got != want {
		t.Errorf("feature hooks = %q, want %q", got, want)
	}
	if got, want := strings.Join(other, "|"), "main pre without|main post1 without|main post2 without"; got != want {
		t.Errorf("other hooks = %q, want %q (seed must never run hooks)", got, want)
	}
}

func TestHookPlaceholdersAndEnvironment(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	out := t.TempDir()
	script := `d="$1/$G10KNG_ENV"; mkdir -p "$d"; shift; pwd > "$d/cwd"; printf '%s\n' "$@" > "$d/args"; env | grep '^G10KNG_' | sort > "$d/env"; readlink "$G10KNG_ENVIRONMENTPATH/$G10KNG_ENV" > "$d/envpath"; (cd "$G10KNG_ENVIRONMENTPATH/$G10KNG_ENV" && pwd -P) > "$d/envreal"`
	f.cfg.G10kng.PostHooks = []config.Hook{shHook("probe", script, out,
		"{{env}}", "{{branch}}", "{{sha}}", "{{slot}}", "{{slot_dir}}", "{{source}}", "x-{{env}}-{{slot}}-y", "{{environmentpath}}", "{{unknown}}")}
	f.mustDeploy(f.engine(WithPostHooks()))

	slot := f.slot("benvin_foo_bar", 1)
	sha := r.sha("benvin/foo-bar")
	d := filepath.Join(out, "benvin_foo_bar")
	if got := strings.TrimSpace(readFile(t, filepath.Join(d, "cwd"))); got != slot {
		t.Errorf("cwd = %s, want %s", got, slot)
	}
	args := strings.Split(strings.TrimSpace(readFile(t, filepath.Join(d, "args"))), "\n")
	envPath := args[7]
	want := []string{"benvin_foo_bar", "benvin/foo-bar", sha, "1", slot, "control", "x-benvin_foo_bar-1-y", envPath, "{{unknown}}"}
	if strings.Join(args, "|") != strings.Join(want, "|") {
		t.Errorf("args = %q\nwant %q", args, want)
	}
	if !strings.HasPrefix(envPath, filepath.Join(f.dataDir, hooksTmpDir)+"/") {
		t.Errorf("environmentpath = %s", envPath)
	}
	if exists(envPath) {
		t.Error("hook environmentpath not cleaned up")
	}
	if got, want := strings.TrimSpace(readFile(t, filepath.Join(d, "envpath"))), filepath.Join("..", "..", "benvin_foo_bar", "1"); got != want {
		t.Errorf("environmentpath/<env> -> %s, want %s", got, want)
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(d, "envreal"))); got != slot {
		t.Errorf("environmentpath/<env> resolves to %s, want %s", got, slot)
	}
	wantEnv := strings.Join([]string{
		"G10KNG_BRANCH=benvin/foo-bar", "G10KNG_ENV=benvin_foo_bar", "G10KNG_ENVIRONMENTPATH=" + envPath,
		"G10KNG_SHA=" + sha, "G10KNG_SLOT=1", "G10KNG_SLOT_DIR=" + slot, "G10KNG_SOURCE=control",
	}, "\n") + "\n"
	if got := readFile(t, filepath.Join(d, "env")); got != wantEnv {
		t.Errorf("env =\n%s\nwant\n%s", got, wantEnv)
	}
	if exists(filepath.Join(out, "seed")) {
		t.Error("hook ran for the seed")
	}
}

// A generate-types style hook writes through environmentpath while the
// basedir link still names the previous slot; its output must land in the
// new slot only.
func TestHookOutputLandsInNewSlotOnly(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	f.cfg.G10kng.PostHooks = []config.Hook{shHook("generate-types",
		`d="$1/$2/.resource_types"; mkdir -p "$d" && rm -f "$d/x.pp" && echo "$G10KNG_SHA" > "$d/x.pp"`,
		"{{environmentpath}}", "{{env}}")}
	e := f.engine(WithPostHooks())
	f.mustDeploy(e)
	sha1 := r.sha("main")
	sha2 := r.commit(map[string]string{"site/role/manifests/a.pp": "class role::a { changed }\n"})
	f.mustDeploy(e)

	if got := strings.TrimSpace(readFile(t, filepath.Join(f.slot("main", 1), ".resource_types/x.pp"))); got != sha1 {
		t.Errorf("old slot types = %s, want %s", got, sha1)
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(f.slot("main", 2), ".resource_types/x.pp"))); got != sha2 {
		t.Errorf("new slot types = %s, want %s", got, sha2)
	}
	for n := 1; n <= 2; n++ {
		seed := slotDir(f.seedDir(), n)
		if exists(filepath.Join(seed, ".resource_types")) {
			t.Errorf("seed slot %d gained hook output", n)
		}
		f.assertClean(seed)
	}
	if !sameInode(t, filepath.Join(slotDir(f.seedDir(), 2), "environment.conf"), filepath.Join(f.slot("main", 2), "environment.conf")) {
		t.Error("new slot no longer hardlinked from the seed")
	}
}

func TestHookTimeoutKillsGroupAndKeepsOldSlot(t *testing.T) {
	old := hookWaitDelay
	hookWaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { hookWaitDelay = old })

	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	e := f.engine(WithPostHooks())
	f.mustDeploy(e)

	pidFile := filepath.Join(t.TempDir(), "pid")
	f.cfg.G10kng.PostHooks = []config.Hook{hook("stuck", 300*time.Millisecond,
		"sh", "-c", `trap '' TERM; sleep 60 & echo $! > "$1"; wait`, "sh", pidFile)}
	r.commit(map[string]string{"data/common.yaml": "---\nkey: new\n"})
	start := time.Now()
	res := f.deploy(e)
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("deploy took %s", took)
	}
	got := res["main"]
	if got.Action != ActionFailed || got.Err == nil || !strings.Contains(got.Err.Error(), "post hook stuck: timed out after 300ms") {
		t.Fatalf("result = %+v", got)
	}
	if f.target("main") != f.slot("main", 1) {
		t.Errorf("link = %s, want old slot", f.target("main"))
	}
	if exists(f.slot("main", 2)) || exists(metaPath(f.envDir("main"), 2)) {
		t.Error("failed slot left behind")
	}
	if m := f.meta(f.envDir("main"), 1); m.State != StateCurrent {
		t.Errorf("old slot state = %s", m.State)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, pidFile)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil && !isZombie(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("hook child %d ignoring SIGTERM survived the timeout", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHookBackgroundChildKilledOnExit(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	pidFile := filepath.Join(t.TempDir(), "pid")
	f.cfg.G10kng.PostHooks = []config.Hook{shHook("bg", `sleep 60 >/dev/null 2>&1 & echo $! > "$1"`, pidFile)}
	if res := f.mustDeploy(f.engine(WithPostHooks())); res["main"].Action != ActionDeployed {
		t.Fatalf("result = %+v", res["main"])
	}
	pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, pidFile)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil && !isZombie(pid) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("background child %d outlived its hook", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHookBackgroundChildHoldingOutputDoesNotBlock(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	h := shHook("bg", `sleep 30 & echo $! > "$1"; echo hi`, pidFile)
	start := time.Now()
	out, err := runHook(t.Context(), h, t.TempDir(), map[string]string{})
	if took := time.Since(start); took > hookWaitDelay/4 {
		t.Errorf("hook took %s", took)
	}
	if err != nil {
		t.Fatalf("hook failed: %v", err)
	}
	if !strings.Contains(out, "hi") {
		t.Errorf("output = %q", out)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, pidFile)))
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(pid, 0) == nil && !isZombie(pid) {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("background child %d outlived its hook", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func isZombie(pid int) bool {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	_, rest, _ := strings.Cut(string(data), ") ")
	return strings.HasPrefix(rest, "Z")
}

func TestFailingHookLogsOutputAndFailsSlot(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	f.cfg.G10kng.PreHooks = []config.Hook{shHook("lint", `echo out-line; echo err-line >&2; exit 3`)}
	var logs bytes.Buffer
	e := f.engine(WithPreHooks(), WithLogger(logging.New(&logs, logging.Text, slog.LevelInfo)))
	res := f.deploy(e)
	if got := res["main"]; got.Action != ActionFailed || !strings.Contains(got.Err.Error(), "pre hook lint: exit status 3") {
		t.Fatalf("result = %+v", got)
	}
	if res[SeedEnv+"/control"].Action != ActionDeployed {
		t.Errorf("seed = %+v", res[SeedEnv+"/control"])
	}
	if !strings.Contains(logs.String(), "\n  | out-line\n  | err-line\n") {
		t.Errorf("hook output not logged:\n%s", logs.String())
	}
	if exists(f.link("main")) {
		t.Error("failed hook swapped the link")
	}
}

func TestMissingHookBinaryFailsSlot(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	f.cfg.G10kng.PostHooks = []config.Hook{hook("nope", time.Minute, filepath.Join(t.TempDir(), "missing"))}
	res := f.deploy(f.engine(WithPostHooks()))
	if got := res["main"]; got.Action != ActionFailed || !errors.Is(got.Err, os.ErrNotExist) {
		t.Errorf("result = %+v", got)
	}
}

func TestTailBufferKeepsEnd(t *testing.T) {
	b := &tailBuffer{limit: 8}
	for _, s := range []string{"0123", "4567", "89ab"} {
		if _, err := b.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	if got := b.String(); got != "[truncated]...456789ab" {
		t.Errorf("tail = %q", got)
	}
}
