package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/IUCLabs/g10kng/internal/config"
)

var baseFiles = map[string]string{
	"environment.conf":            "modulepath = site:modules\n",
	"Puppetfile":                  "mod 'stdlib'\n",
	"site/role/manifests/a.pp":    "class role::a {}\n",
	"site/role/manifests/b.pp":    "class role::b {}\n",
	"site/profile/manifests/c.pp": "class profile::c {}\n",
	"data/common.yaml":            "---\nkey: value\n",
}

func newBranchedRemote(t *testing.T) *remote {
	r := newRemote(t, baseFiles)
	r.checkout("-b", "benvin/foo-bar")
	r.commit(map[string]string{"data/branch.yaml": "---\nbranch: true\n"})
	r.checkout("main")
	return r
}

func TestFirstDeploy(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	res := f.mustDeploy(f.engine())

	for env, want := range map[string]Action{"seed/control": ActionDeployed, "main": ActionDeployed, "benvin_foo_bar": ActionDeployed} {
		if got := res[env]; got.Action != want || got.Slot != 1 {
			t.Errorf("%s: got %+v, want %s slot 1", env, got, want)
		}
	}
	if f.target("main") != f.slot("main", 1) || f.target("benvin_foo_bar") != f.slot("benvin_foo_bar", 1) {
		t.Fatalf("links: main=%s benvin_foo_bar=%s", f.target("main"), f.target("benvin_foo_bar"))
	}
	m := f.meta(f.envDir("benvin_foo_bar"), 1)
	want := Metadata{Env: "benvin_foo_bar", Branch: "benvin/foo-bar", Source: "control", SHA: r.sha("benvin/foo-bar"), Slot: 1, State: StateCurrent, CreatedAt: f.clock}
	if !reflect.DeepEqual(m, want) {
		t.Errorf("metadata = %+v, want %+v", m, want)
	}
	slot := f.slot("benvin_foo_bar", 1)
	if got := readFile(t, filepath.Join(slot, "data/branch.yaml")); got != "---\nbranch: true\n" {
		t.Errorf("branch file = %q", got)
	}
	if head := gitT(t, slot, "rev-parse", "HEAD"); head != r.sha("benvin/foo-bar") {
		t.Errorf("slot HEAD = %s", head)
	}
	f.assertClean(slot)
	f.assertClean(f.slot("main", 1))
	f.assertClean(slotDir(f.seedDir(), 1))

	seedFile := filepath.Join(slotDir(f.seedDir(), 1), "site/role/manifests/a.pp")
	if !sameInode(t, seedFile, filepath.Join(slot, "site/role/manifests/a.pp")) {
		t.Error("unchanged file is not hardlinked from the seed")
	}
	if sameInode(t, filepath.Join(slotDir(f.seedDir(), 1), ".git"), filepath.Join(slot, ".git")) {
		t.Error(".git must belong to the slot's own worktree")
	}
}

func TestSeedNeverLinkedIntoBasedir(t *testing.T) {
	r := newRemote(t, baseFiles)
	r.checkout("-b", "seed")
	r.commit(map[string]string{"x": "y\n"})
	r.checkout("main")
	f := newFixture(t, r)
	res := f.deploy(f.engine())

	if res["seed"].Action != ActionFailed {
		t.Errorf("branch named seed: got %+v, want reserved failure", res["seed"])
	}
	entries, err := os.ReadDir(f.basedir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() != "main" {
			t.Errorf("unexpected basedir entry %q", e.Name())
		}
	}
	if m := f.meta(f.seedDir(), 1); m.Branch != "main" || m.State != StateCurrent {
		t.Errorf("seed metadata = %+v", m)
	}
}

func TestIncrementalDeployNeverWritesSeedInodes(t *testing.T) {
	r := newBranchedRemote(t)
	if err := os.Symlink("a.pp", filepath.Join(r.dir, "site/role/manifests/link.pp")); err != nil {
		t.Fatal(err)
	}
	r.commit(nil)
	r.checkout("benvin/foo-bar")
	gitT(t, r.dir, "merge", "--quiet", "main")
	r.checkout("main")

	f := newFixture(t, r)
	e := f.engine()
	f.mustDeploy(e)
	seed := slotDir(f.seedDir(), 1)
	seedA := filepath.Join(seed, "site/role/manifests/a.pp")
	seedB := filepath.Join(seed, "site/role/manifests/b.pp")
	seedBInfo, err := os.Stat(seedB)
	if err != nil {
		t.Fatal(err)
	}

	r.checkout("benvin/foo-bar")
	r.commit(map[string]string{
		"site/role/manifests/a.pp":     "class role::a { notify { 'changed': } }\n",
		"site/profile/manifests/c.pp":  "",
		"data/common.yaml":             "",
		"data/common.yaml/nested.yaml": "---\nnow: a dir\n",
		"site/new.pp":                  "class new {}\n",
	})
	if err := os.Chmod(filepath.Join(r.dir, "site/role/manifests/b.pp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(r.dir, "site/role/manifests/link.pp")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("b.pp", filepath.Join(r.dir, "site/role/manifests/link.pp")); err != nil {
		t.Fatal(err)
	}
	r.commit(nil)
	r.checkout("main")

	f.clock = f.clock.Add(time.Hour)
	res := f.mustDeploy(e)
	if res["benvin_foo_bar"].Action != ActionDeployed || res["benvin_foo_bar"].Slot != 2 {
		t.Fatalf("branch result = %+v", res["benvin_foo_bar"])
	}
	if res["main"].Action != ActionUnchanged || res["seed/control"].Action != ActionUnchanged {
		t.Errorf("main=%+v seed=%+v, want unchanged", res["main"], res["seed/control"])
	}

	if got := readFile(t, seedA); got != baseFiles["site/role/manifests/a.pp"] {
		t.Errorf("seed a.pp modified through a hardlink: %q", got)
	}
	if fi, err := os.Stat(seedB); err != nil || fi.Mode() != seedBInfo.Mode() {
		t.Errorf("seed b.pp mode changed: %v (was %v), err %v", fi.Mode(), seedBInfo.Mode(), err)
	}
	for _, p := range []string{"site/profile/manifests/c.pp", "data/common.yaml"} {
		if got := readFile(t, filepath.Join(seed, p)); got != baseFiles[p] {
			t.Errorf("seed %s = %q", p, got)
		}
	}
	if got, _ := os.Readlink(filepath.Join(seed, "site/role/manifests/link.pp")); got != "a.pp" {
		t.Errorf("seed symlink retargeted to %q", got)
	}
	f.assertClean(seed)

	slot := f.slot("benvin_foo_bar", 2)
	if f.target("benvin_foo_bar") != slot {
		t.Fatalf("link = %s", f.target("benvin_foo_bar"))
	}
	if sameInode(t, seedA, filepath.Join(slot, "site/role/manifests/a.pp")) {
		t.Error("changed file still shares the seed inode")
	}
	if got := readFile(t, filepath.Join(slot, "site/role/manifests/a.pp")); got != "class role::a { notify { 'changed': } }\n" {
		t.Errorf("slot a.pp = %q", got)
	}
	if fi, err := os.Stat(filepath.Join(slot, "site/role/manifests/b.pp")); err != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Errorf("slot b.pp not executable: %v %v", fi, err)
	}
	if got, _ := os.Readlink(filepath.Join(slot, "site/role/manifests/link.pp")); got != "b.pp" {
		t.Errorf("slot symlink = %q", got)
	}
	if exists(filepath.Join(slot, "site/profile/manifests/c.pp")) {
		t.Error("deleted file still present in slot")
	}
	if got := readFile(t, filepath.Join(slot, "data/common.yaml/nested.yaml")); got != "---\nnow: a dir\n" {
		t.Errorf("file->dir replacement = %q", got)
	}
	if !sameInode(t, filepath.Join(seed, "environment.conf"), filepath.Join(slot, "environment.conf")) {
		t.Error("unchanged file not hardlinked from seed")
	}
	f.assertClean(slot)

	old := f.meta(f.envDir("benvin_foo_bar"), 1)
	if old.State != StateRetired || old.RetiredAt == nil || !old.RetiredAt.Equal(f.clock) {
		t.Errorf("previous slot metadata = %+v", old)
	}
	if cur := f.meta(f.envDir("benvin_foo_bar"), 2); cur.State != StateCurrent || cur.SHA != r.sha("benvin/foo-bar") {
		t.Errorf("new slot metadata = %+v", cur)
	}
}

func TestSeedAdvancesFromPreviousSeed(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	e := f.engine()
	f.mustDeploy(e)
	r.commit(map[string]string{"data/common.yaml": "---\nkey: new\n"})
	res := f.mustDeploy(e)

	if res["seed/control"].Slot != 2 || res["main"].Slot != 2 {
		t.Fatalf("results = %+v", res)
	}
	seed1, seed2 := slotDir(f.seedDir(), 1), slotDir(f.seedDir(), 2)
	if got := readFile(t, filepath.Join(seed1, "data/common.yaml")); got != baseFiles["data/common.yaml"] {
		t.Errorf("old seed mutated: %q", got)
	}
	if !sameInode(t, filepath.Join(seed1, "Puppetfile"), filepath.Join(seed2, "Puppetfile")) {
		t.Error("new seed not built from previous seed")
	}
	if !sameInode(t, filepath.Join(seed2, "data/common.yaml"), filepath.Join(f.slot("main", 2), "data/common.yaml")) {
		t.Error("env not seeded from the refreshed seed")
	}
	if target, _ := os.Readlink(filepath.Join(f.seedDir(), "current")); target != "2" || seed2 != slotDir(f.seedDir(), 2) {
		t.Errorf("seed current = %s", target)
	}
	f.assertClean(seed2)
	f.assertClean(f.slot("main", 2))
}

func TestUnchangedIsNoop(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	e := f.engine()
	f.mustDeploy(e)
	before := readFile(t, metaPath(f.envDir("main"), 1))

	f.clock = f.clock.Add(time.Hour)
	res := f.mustDeploy(e)
	for env, got := range res {
		if got.Action != ActionUnchanged || got.Slot != 1 {
			t.Errorf("%s: %+v, want unchanged slot 1", env, got)
		}
	}
	if exists(f.slot("main", 2)) || exists(f.slot("benvin_foo_bar", 2)) {
		t.Error("no-op deploy created a slot")
	}
	if after := readFile(t, metaPath(f.envDir("main"), 1)); after != before {
		t.Errorf("metadata rewritten:\n%s\nvs\n%s", before, after)
	}
}

func TestCrashBetweenMetadataAndSwap(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	e := f.engine()
	f.mustDeploy(e)

	r.checkout("benvin/foo-bar")
	sha := r.commit(map[string]string{"data/branch.yaml": "---\nbranch: 2\n"})
	r.checkout("main")
	crash := errors.New("crash")
	e.beforeSwap = func(env string, _ int) error {
		if env == "benvin_foo_bar" {
			return crash
		}
		return nil
	}
	res := f.deploy(e)
	if !errors.Is(res["benvin_foo_bar"].Err, crash) {
		t.Fatalf("result = %+v", res["benvin_foo_bar"])
	}
	if f.meta(f.envDir("benvin_foo_bar"), 2).State != StateCurrent || f.target("benvin_foo_bar") != f.slot("benvin_foo_bar", 1) {
		t.Fatal("expected metadata ahead of the link after the crash")
	}

	f.clock = f.clock.Add(time.Minute)
	st, err := e.reconcile(envRef{name: "benvin_foo_bar", dir: f.envDir("benvin_foo_bar"), link: f.link("benvin_foo_bar")}, true)
	if err != nil {
		t.Fatal(err)
	}
	if st.current != 1 {
		t.Errorf("reconcile current = %d, want the linked slot 1", st.current)
	}
	if m := f.meta(f.envDir("benvin_foo_bar"), 2); m.State != StateRetired || m.RetiredAt == nil {
		t.Errorf("unlinked slot metadata = %+v, want retired", m)
	}
	if m := f.meta(f.envDir("benvin_foo_bar"), 1); m.State != StateCurrent || m.RetiredAt != nil {
		t.Errorf("linked slot metadata = %+v, want current", m)
	}

	e.beforeSwap = nil
	res = f.mustDeploy(e)
	if got := res["benvin_foo_bar"]; got.Action != ActionRestored || got.Slot != 2 {
		t.Errorf("result = %+v, want restored slot 2", got)
	}
	if exists(f.slot("benvin_foo_bar", 3)) {
		t.Error("rebuilt instead of swapping in the already built slot")
	}
	if f.target("benvin_foo_bar") != f.slot("benvin_foo_bar", 2) {
		t.Errorf("link = %s", f.target("benvin_foo_bar"))
	}
	if m := f.meta(f.envDir("benvin_foo_bar"), 2); m.State != StateCurrent || m.RetiredAt != nil || m.SHA != sha {
		t.Errorf("slot 2 metadata = %+v", m)
	}
	if m := f.meta(f.envDir("benvin_foo_bar"), 1); m.State != StateRetired {
		t.Errorf("slot 1 metadata = %+v", m)
	}
}

func TestManualRelinkIsTruth(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	e := f.engine()
	f.mustDeploy(e)
	r.commit(map[string]string{"x.pp": "x\n"})
	f.mustDeploy(e)

	if err := swapLink(f.link("main"), f.slot("main", 1)); err != nil {
		t.Fatal(err)
	}
	r.commit(map[string]string{"y.pp": "y\n"})
	e.beforeSwap = func(env string, _ int) error {
		if env == "main" {
			if m := f.meta(f.envDir("main"), 2); m.State != StateRetired {
				t.Errorf("slot 2 metadata before swap = %+v, want retired after relink", m)
			}
		}
		return nil
	}
	res := f.mustDeploy(e)
	if res["main"].Slot != 3 || f.target("main") != f.slot("main", 3) {
		t.Errorf("result = %+v link = %s", res["main"], f.target("main"))
	}
}

func TestFailedBuildLeavesNoMetadataAndSkipsSlot(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	fail := true
	step := func(_ context.Context, b *Build) error {
		if fail && b.Env == "benvin_foo_bar" {
			return errors.New("hook failed")
		}
		return nil
	}
	e := f.engine(WithSteps(step))
	res := f.deploy(e)
	if res["benvin_foo_bar"].Action != ActionFailed || res["main"].Action != ActionDeployed {
		t.Fatalf("results = %+v", res)
	}
	if exists(f.slot("benvin_foo_bar", 1)) {
		t.Error("failed slot dir not removed at the end of the run")
	}
	if wt := gitT(t, "", "--git-dir="+f.cacheDir(), "worktree", "list", "--porcelain"); strings.Contains(wt, f.slot("benvin_foo_bar", 1)) {
		t.Errorf("failed slot still registered as a worktree:\n%s", wt)
	}
	if exists(metaPath(f.envDir("benvin_foo_bar"), 1)) || exists(f.link("benvin_foo_bar")) {
		t.Fatal("failed build wrote metadata or a link")
	}
	if !exists(f.slot("main", 1)) {
		t.Error("gc removed a good slot")
	}

	fail = false
	res = f.mustDeploy(e)
	if got := res["benvin_foo_bar"]; got.Action != ActionDeployed || got.Slot != 2 {
		t.Errorf("result = %+v, want deployed slot 2", got)
	}
	if f.target("benvin_foo_bar") != f.slot("benvin_foo_bar", 2) {
		t.Errorf("link = %s", f.target("benvin_foo_bar"))
	}
	if exists(metaPath(f.envDir("benvin_foo_bar"), 1)) {
		t.Error("failed slot gained metadata")
	}
}

func TestEmptiedRemoteKeepsLinks(t *testing.T) {
	for name, break_ := range map[string]func(r *remote){
		"no branches": func(r *remote) {
			gitT(t, r.dir, "update-ref", "-d", "refs/heads/benvin/foo-bar")
			gitT(t, r.dir, "update-ref", "-d", "refs/heads/main")
		},
		"no default branch": func(r *remote) {
			gitT(t, r.dir, "symbolic-ref", "HEAD", "refs/heads/gone")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newBranchedRemote(t)
			f := newFixture(t, r)
			e := f.engine()
			f.mustDeploy(e)

			break_(r)
			res := f.deploy(e)
			if res["seed/control"].Action != ActionFailed {
				t.Errorf("seed = %+v, want failed", res["seed/control"])
			}
			for _, env := range []string{"main", "benvin_foo_bar"} {
				if got, ok := res[env]; ok {
					t.Errorf("%s reported %+v", env, got)
				}
				if f.target(env) != f.slot(env, 1) {
					t.Errorf("%s link = %s", env, f.target(env))
				}
				if m := f.meta(f.envDir(env), 1); m.State != StateCurrent {
					t.Errorf("%s metadata = %+v", env, m)
				}
			}
		})
	}
}

func TestStaleTmpLinkRemoved(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	e := f.engine()
	f.mustDeploy(e)

	stale := []string{
		filepath.Join(f.basedir, ".main"+tmpLinkSuffix),
		filepath.Join(f.basedir, ".gone"+tmpLinkSuffix),
		filepath.Join(f.seedDir(), ".current"+tmpLinkSuffix),
	}
	for _, p := range stale {
		if err := os.Symlink(f.slot("main", 1), p); err != nil {
			t.Fatal(err)
		}
	}
	keep := filepath.Join(f.basedir, ".keep"+tmpLinkSuffix)
	if err := os.WriteFile(keep, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	res := f.mustDeploy(e)
	for env, got := range res {
		if got.Action != ActionUnchanged {
			t.Errorf("%s: %+v", env, got)
		}
	}
	for _, p := range stale {
		if exists(p) {
			t.Errorf("stale link %s left behind", p)
		}
	}
	if !exists(keep) {
		t.Error("removed a regular file that only looks like a temp link")
	}
}

func TestParallelMultiEnvDeploy(t *testing.T) {
	r := newRemote(t, baseFiles)
	var envs []string
	for i := range 12 {
		branch := fmt.Sprintf("feature/%02d", i)
		r.checkout("-b", branch, "main")
		r.commit(map[string]string{fmt.Sprintf("site/f%02d.pp", i): "x\n"})
		envs = append(envs, fmt.Sprintf("feature_%02d", i))
	}
	r.checkout("main")
	f := newFixture(t, r)
	f.cfg.G10kng.Workers = 4
	e := f.engine()
	res := f.mustDeploy(e)

	seed := slotDir(f.seedDir(), 1)
	for _, env := range append(envs, "main") {
		if res[env].Action != ActionDeployed {
			t.Errorf("%s = %+v", env, res[env])
			continue
		}
		slot := f.slot(env, 1)
		if f.target(env) != slot {
			t.Errorf("%s link = %s", env, f.target(env))
		}
		if !sameInode(t, filepath.Join(seed, "Puppetfile"), filepath.Join(slot, "Puppetfile")) {
			t.Errorf("%s not hardlinked from seed", env)
		}
		f.assertClean(slot)
	}
}

func TestStepReplacingFileLeavesSeedUntouched(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	step := func(_ context.Context, b *Build) error {
		if b.Env != "main" {
			return nil
		}
		p := filepath.Join(b.Dir, "environment.conf")
		if err := os.Remove(p); err != nil {
			return err
		}
		return os.WriteFile(p, []byte("modulepath = generated\n"), 0o644)
	}
	f.mustDeploy(f.engine(WithSteps(step)))

	seedFile := filepath.Join(slotDir(f.seedDir(), 1), "environment.conf")
	if got := readFile(t, seedFile); got != baseFiles["environment.conf"] {
		t.Errorf("seed environment.conf = %q", got)
	}
	slotFile := filepath.Join(f.slot("main", 1), "environment.conf")
	if got := readFile(t, slotFile); got != "modulepath = generated\n" {
		t.Errorf("slot environment.conf = %q", got)
	}
	if sameInode(t, seedFile, slotFile) {
		t.Error("replaced file still shares the seed inode")
	}
	if !sameInode(t, seedFile, filepath.Join(f.slot("benvin_foo_bar", 1), "environment.conf")) {
		t.Error("sibling slot lost its hardlink to the seed")
	}
}

func TestLinkFallsBackToCopyOnEMLINK(t *testing.T) {
	r := newBranchedRemote(t)
	if err := os.Symlink("a.pp", filepath.Join(r.dir, "site/role/manifests/link.pp")); err != nil {
		t.Fatal(err)
	}
	r.commit(nil)
	f := newFixture(t, r)
	e := f.engine()
	e.link = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: syscall.EMLINK}
	}
	f.mustDeploy(e)

	seed := slotDir(f.seedDir(), 1)
	slot := f.slot("main", 1)
	for p := range baseFiles {
		seedFile, slotFile := filepath.Join(seed, p), filepath.Join(slot, p)
		if sameInode(t, seedFile, slotFile) {
			t.Errorf("%s shares the seed inode despite EMLINK", p)
		}
		if fi, err := os.Stat(seedFile); err != nil || fi.Sys().(*syscall.Stat_t).Nlink != 1 {
			t.Errorf("seed %s link count changed: %v", p, err)
		}
		if got := readFile(t, slotFile); got != baseFiles[p] {
			t.Errorf("slot %s = %q", p, got)
		}
	}
	if got, _ := os.Readlink(filepath.Join(slot, "site/role/manifests/link.pp")); got != "a.pp" {
		t.Errorf("copied symlink = %q", got)
	}
	f.assertClean(slot)
	f.assertClean(seed)
}

func TestSeedModeCheckout(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	f.cfg.G10kng.SeedMode = config.SeedModeCheckout
	e := f.engine()
	var seedDirs []string
	e.steps = append(e.steps, func(_ context.Context, b *Build) error {
		if b.Env == "main" {
			seedDirs = append(seedDirs, b.SeedDir)
		}
		return nil
	})
	f.mustDeploy(e)

	seed := slotDir(f.seedDir(), 1)
	if len(seedDirs) != 1 || seedDirs[0] != seed {
		t.Errorf("step saw seed dirs %v, want %s", seedDirs, seed)
	}
	for _, env := range []string{"main", "benvin_foo_bar"} {
		slot := f.slot(env, 1)
		if sameInode(t, filepath.Join(seed, "Puppetfile"), filepath.Join(slot, "Puppetfile")) {
			t.Errorf("%s hardlinked from seed in checkout mode", env)
		}
		if f.target(env) != slot {
			t.Errorf("%s link = %s", env, f.target(env))
		}
		f.assertClean(slot)
	}
	if got := readFile(t, filepath.Join(f.slot("benvin_foo_bar", 1), "data/branch.yaml")); got != "---\nbranch: true\n" {
		t.Errorf("branch file = %q", got)
	}
	f.assertClean(seed)
}

func TestDeletedBranchIsUnlinkedAndRetired(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	e := f.engine()
	f.mustDeploy(e)

	gitT(t, r.dir, "branch", "-D", "benvin/foo-bar")
	f.clock = f.clock.Add(time.Hour)
	res := f.mustDeploy(e)
	if res["benvin_foo_bar"].Action != ActionRemoved {
		t.Errorf("result = %+v", res["benvin_foo_bar"])
	}
	if exists(f.link("benvin_foo_bar")) {
		t.Error("link not removed")
	}
	if m := f.meta(f.envDir("benvin_foo_bar"), 1); m.State != StateRetired || !m.RetiredAt.Equal(f.clock) {
		t.Errorf("metadata = %+v", m)
	}
	if !exists(f.slot("benvin_foo_bar", 1)) {
		t.Error("slot dir removed; that is gc's job")
	}
	if f.target("main") != f.slot("main", 1) {
		t.Error("unrelated env disturbed")
	}
	if res := f.mustDeploy(e); res["benvin_foo_bar"].Action != "" {
		t.Errorf("already removed env reported again: %+v", res["benvin_foo_bar"])
	}
}

func TestFailedSourceKeepsItsEnvsWhileHealthySourceRetires(t *testing.T) {
	r := newBranchedRemote(t)
	other := newBranchedRemote(t)
	f := newFixture(t, r)
	raw := "sources:\n  control:\n    remote: " + r.dir + "\n    basedir: " + f.basedir +
		"\n  other:\n    remote: " + other.dir + "\n    basedir: " + f.basedir + "\n    prefix: true\n" +
		"g10kng:\n  data_dir: " + f.dataDir + "\n  workers: 4\n"
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	f.cfg = cfg
	e := f.engine()
	f.mustDeploy(e)

	if err := os.Rename(other.dir, other.dir+".gone"); err != nil {
		t.Fatal(err)
	}
	gitT(t, r.dir, "branch", "-D", "benvin/foo-bar")
	f.clock = f.clock.Add(time.Hour)
	res := f.deploy(e)
	if res["seed/other"].Action != ActionFailed {
		t.Errorf("seed/other = %+v, want failed", res["seed/other"])
	}
	for _, env := range []string{"other_main", "other_benvin_foo_bar"} {
		if got, ok := res[env]; ok {
			t.Errorf("%s reported %+v", env, got)
		}
		if f.target(env) != f.slot(env, 1) {
			t.Errorf("%s link = %s", env, f.target(env))
		}
		if m := f.meta(f.envDir(env), 1); m.State != StateCurrent {
			t.Errorf("%s metadata = %+v", env, m)
		}
	}
	if res["benvin_foo_bar"].Action != ActionRemoved {
		t.Errorf("benvin_foo_bar = %+v", res["benvin_foo_bar"])
	}
	if exists(f.link("benvin_foo_bar")) {
		t.Error("benvin_foo_bar link not removed")
	}
	if m := f.meta(f.envDir("benvin_foo_bar"), 1); m.State != StateRetired || !m.RetiredAt.Equal(f.clock) {
		t.Errorf("benvin_foo_bar metadata = %+v", m)
	}
	if res["main"].Action != ActionUnchanged {
		t.Errorf("main = %+v", res["main"])
	}
}

func TestUnlinkFailureKeepsSlotCurrent(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	e := f.engine()
	f.mustDeploy(e)

	gitT(t, r.dir, "branch", "-D", "benvin/foo-bar")
	e.remove = func(string) error { return syscall.EACCES }
	res := f.deploy(e)
	if got := res["benvin_foo_bar"]; got.Action != ActionFailed || !errors.Is(got.Err, syscall.EACCES) {
		t.Errorf("result = %+v", got)
	}
	if f.target("benvin_foo_bar") != f.slot("benvin_foo_bar", 1) {
		t.Errorf("link = %s", f.target("benvin_foo_bar"))
	}
	if m := f.meta(f.envDir("benvin_foo_bar"), 1); m.State != StateCurrent || m.RetiredAt != nil {
		t.Errorf("still-linked slot retired: %+v", m)
	}

	e.remove = os.Remove
	if res := f.mustDeploy(e); res["benvin_foo_bar"].Action != ActionRemoved {
		t.Errorf("retry = %+v", res["benvin_foo_bar"])
	}
}

func TestDanglingLinkRebuilds(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	e := f.engine()
	f.mustDeploy(e)
	if err := os.RemoveAll(f.slot("main", 1)); err != nil {
		t.Fatal(err)
	}
	res := f.mustDeploy(e)
	if got := res["main"]; got.Action != ActionDeployed || got.Slot != 2 {
		t.Errorf("result = %+v, want rebuild into slot 2", got)
	}
	if f.target("main") != f.slot("main", 2) {
		t.Errorf("link = %s", f.target("main"))
	}
	if m := f.meta(f.envDir("main"), 1); m.State != StateRetired {
		t.Errorf("slot 1 metadata = %+v", m)
	}
}

func TestDeploySelectedOnly(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	e := f.engine()
	res := f.mustDeploy(e, "benvin_foo_bar")
	if res["benvin_foo_bar"].Action != ActionDeployed || res["seed/control"].Action != ActionDeployed {
		t.Errorf("results = %+v", res)
	}
	if _, ok := res["main"]; ok || exists(f.link("main")) {
		t.Error("unselected env deployed")
	}
	if _, err := e.Deploy(context.Background(), []string{"nope"}); err == nil {
		t.Error("unknown env accepted")
	}
}

func TestBasedirDirectoryIsNotReplaced(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	if err := os.MkdirAll(filepath.Join(f.link("main"), "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	res := f.deploy(f.engine())
	if !errors.Is(res["main"].Err, ErrNotSymlink) {
		t.Errorf("result = %+v", res["main"])
	}
	if !exists(filepath.Join(f.link("main"), "keep")) {
		t.Error("existing directory clobbered")
	}
}

func TestBranchCollision(t *testing.T) {
	r := newRemote(t, baseFiles)
	gitT(t, r.dir, "branch", "a/b")
	gitT(t, r.dir, "branch", "a-b")
	f := newFixture(t, r)
	res := f.deploy(f.engine())
	if res["a_b"].Action != ActionFailed || exists(f.link("a_b")) {
		t.Errorf("collision result = %+v", res["a_b"])
	}
	if res["main"].Action != ActionDeployed {
		t.Errorf("main = %+v", res["main"])
	}
}

func TestStatus(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	e := f.engine()
	f.mustDeploy(e)
	r.commit(map[string]string{"z.pp": "z\n"})
	f.mustDeploy(e)

	rows, err := e.Status()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]StatusRow{}
	for _, row := range rows {
		got[fmt.Sprintf("%s#%d", row.Env, row.Slot)] = row
	}
	if row := got["main#1"]; row.State != "retired" || row.Target != "" {
		t.Errorf("main#1 = %+v", row)
	}
	if row := got["main#2"]; row.State != "current" || row.Target != f.slot("main", 2) || row.SHA != r.sha("main") {
		t.Errorf("main#2 = %+v", row)
	}
	if row := got["seed/control#2"]; row.State != "current" || row.Target != slotDir(f.seedDir(), 2) {
		t.Errorf("seed/control#2 = %+v", row)
	}
	if len(rows) != 5 {
		t.Errorf("rows = %+v", rows)
	}
}

func TestStatusReportsInvalidEnvAndContinues(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	e := f.engine()
	f.mustDeploy(e)
	if err := os.Remove(f.link("benvin_foo_bar")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.link("benvin_foo_bar"), 0o755); err != nil {
		t.Fatal(err)
	}

	rows, err := e.Status()
	if err != nil {
		t.Fatal(err)
	}
	var invalid, main bool
	for _, row := range rows {
		switch {
		case row.Env == "benvin_foo_bar":
			invalid = row.State == "invalid" && strings.Contains(row.Target, "not a symlink")
		case row.Env == "main" && row.State == "current":
			main = true
		}
	}
	if !invalid || !main {
		t.Errorf("rows = %+v", rows)
	}
}

func TestStaleExportDirRemoved(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	e := f.engine()
	f.mustDeploy(e)

	stale := filepath.Join(f.cfg.CacheDir, ".export-123")
	if err := os.MkdirAll(filepath.Join(stale, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stale, "sub", "index"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(f.cfg.CacheDir, ".export-file")
	if err := os.WriteFile(keep, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	f.mustDeploy(e)
	if exists(stale) {
		t.Error("stale export dir left behind")
	}
	if !exists(keep) || !exists(f.cacheDir()) {
		t.Error("removed cache content that is not an export dir")
	}
}
