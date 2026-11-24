package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func (f *fixture) gc(e *Engine) []Result {
	f.t.Helper()
	res, err := e.GC(context.Background())
	if err != nil {
		f.t.Fatalf("gc: %v", err)
	}
	return res
}

func (f *fixture) worktrees() string {
	f.t.Helper()
	return gitT(f.t, "", "--git-dir="+f.cacheDir(), "worktree", "list", "--porcelain")
}

func TestGCRemovesOnlyExpiredRetiredSlots(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	f.mustDeploy(f.engine())
	r.commit(map[string]string{"data/common.yaml": "---\nkey: two\n"})
	f.mustDeploy(f.engine())
	retiredAt := f.clock

	f.clock = retiredAt.Add(59 * time.Minute)
	if res := f.gc(f.engine()); len(res) != 0 {
		t.Fatalf("gc before retention removed %+v", res)
	}
	if !exists(f.slot("main", 1)) || !exists(metaPath(f.envDir("main"), 1)) {
		t.Fatal("retired slot removed before retention")
	}

	f.clock = retiredAt.Add(time.Hour)
	res := f.gc(f.engine())
	got := map[string]int{}
	for _, r := range res {
		if r.Action != ActionCollected {
			t.Errorf("result %+v", r)
		}
		got[r.Env] = r.Slot
	}
	if got["main"] != 1 || got[SeedEnv+"/control"] != 1 || len(got) != 2 {
		t.Errorf("collected = %v", got)
	}
	if exists(f.slot("main", 1)) || exists(metaPath(f.envDir("main"), 1)) || exists(slotDir(f.seedDir(), 1)) {
		t.Error("expired slot or its metadata kept")
	}
	if f.target("main") != f.slot("main", 2) || f.meta(f.envDir("main"), 2).State != StateCurrent {
		t.Error("current slot disturbed")
	}
	if !exists(filepath.Join(f.envDir("main"), lastSlotFile)) {
		t.Error(".last-slot removed from a live env")
	}
	if wt := f.worktrees(); strings.Contains(wt, f.slot("main", 1)+"\n") {
		t.Errorf("collected slot still a worktree:\n%s", wt)
	}
	if res := f.mustDeploy(f.engine()); res["main"].Action != ActionUnchanged {
		t.Errorf("deploy after gc = %+v", res["main"])
	}
}

func TestGCNeverRemovesLinkedSlot(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	f.mustDeploy(f.engine())
	r.commit(map[string]string{"data/common.yaml": "---\nkey: two\n"})
	f.mustDeploy(f.engine())

	if err := swapLink(f.link("main"), f.slot("main", 1)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.slot("main", 2), filepath.Join(f.basedir, "alias")); err != nil {
		t.Fatal(err)
	}
	f.clock = f.clock.Add(24 * time.Hour)
	if res := f.gc(f.engine()); len(res) != 1 || res[0].Env != SeedEnv+"/control" {
		t.Errorf("gc removed %+v", res)
	}
	for n := 1; n <= 2; n++ {
		if !exists(f.slot("main", n)) || !exists(metaPath(f.envDir("main"), n)) {
			t.Errorf("linked slot %d removed", n)
		}
	}
	if !exists(slotDir(f.seedDir(), 2)) {
		t.Error("current seed slot removed")
	}
}

func TestGCSurvivesCrashMidRemoval(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	f.mustDeploy(f.engine())
	sha1 := r.sha("main")
	r.commit(map[string]string{"data/common.yaml": "---\nkey: two\n"})
	f.mustDeploy(f.engine())
	f.clock = f.clock.Add(2 * time.Hour)

	crashing := f.engine()
	crashing.removeAll = func(p string) error {
		if !strings.Contains(filepath.Base(p), trashPrefix) || !exists(p) {
			return os.RemoveAll(p)
		}
		if err := os.Remove(filepath.Join(p, "environment.conf")); err != nil {
			return err
		}
		return errors.New("crashed")
	}
	if _, err := crashing.GC(context.Background()); err == nil {
		t.Fatal("injected crash not reported")
	}
	trash := filepath.Join(f.envDir("main"), trashPrefix+"1")
	if !exists(trash) || exists(f.slot("main", 1)) || !exists(metaPath(f.envDir("main"), 1)) {
		t.Fatal("crash did not leave a renamed half-deleted slot with its metadata")
	}

	gitT(t, r.dir, "reset", "--quiet", "--hard", sha1)
	res := f.mustDeploy(f.engine())
	if got := res["main"]; got.Action != ActionDeployed || got.Slot != 3 {
		t.Errorf("result = %+v, want a fresh slot 3, not the half-deleted slot 1", got)
	}
	if got := readFile(t, filepath.Join(f.link("main"), "environment.conf")); got != baseFiles["environment.conf"] {
		t.Errorf("environment.conf = %q", got)
	}
	if exists(trash) || exists(metaPath(f.envDir("main"), 1)) {
		t.Error("crash leftovers not collected by the next run")
	}
}

func TestGCRemovesGoneEnvDirOnlyWhenEmpty(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	e := f.engine()
	f.mustDeploy(e)
	gitT(t, r.dir, "branch", "-D", "benvin/foo-bar")
	f.mustDeploy(e)
	if !exists(f.envDir("benvin_foo_bar")) {
		t.Fatal("env dir removed while its retired slot is within retention")
	}

	f.clock = f.clock.Add(time.Hour)
	if _, err := f.engine().GC(context.Background()); err != nil {
		t.Fatal(err)
	}
	if exists(f.slot("benvin_foo_bar", 1)) {
		t.Fatal("expired slot of a gone env kept")
	}
	if !exists(filepath.Join(f.envDir("benvin_foo_bar"), lastSlotFile)) {
		t.Error("standalone gc removed an env dir it cannot know is gone")
	}
	f.mustDeploy(e)
	if exists(f.envDir("benvin_foo_bar")) {
		t.Error("empty dir of a gone env kept")
	}
	if !exists(f.envDir("main")) {
		t.Error("live env dir removed")
	}
}

func TestDeployWithoutGCKeepsExpiredSlots(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	f.mustDeploy(f.engine())
	r.commit(map[string]string{"data/common.yaml": "---\nkey: two\n"})
	f.mustDeploy(f.engine())
	f.clock = f.clock.Add(2 * time.Hour)
	f.mustDeploy(f.engine(WithoutGC()))
	if !exists(f.slot("main", 1)) {
		t.Error("WithoutGC deploy collected a slot")
	}
	f.mustDeploy(f.engine())
	if exists(f.slot("main", 1)) {
		t.Error("deploy did not gc the expired slot")
	}
}
