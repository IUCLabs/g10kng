package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLinksAreRelative(t *testing.T) {
	f := newFixture(t, newRemote(t, baseFiles))
	f.mustDeploy(f.engine())
	if raw, _ := os.Readlink(f.link("main")); raw != filepath.Join("..", "data", "main", "1") {
		t.Errorf("main -> %s", raw)
	}
	if raw, _ := os.Readlink(filepath.Join(f.seedDir(), "current")); raw != "1" {
		t.Errorf("seed current -> %s", raw)
	}
}

func TestRemountedParentKeepsWorking(t *testing.T) {
	r := newBranchedRemote(t)
	root := t.TempDir()
	f := newFixtureAt(t, r, filepath.Join(root, "a"))
	f.mustDeploy(f.engine())
	if err := os.Rename(filepath.Join(root, "a"), filepath.Join(root, "b")); err != nil {
		t.Fatal(err)
	}
	f = newFixtureAt(t, r, filepath.Join(root, "b"))

	for _, env := range []string{"main", "benvin_foo_bar"} {
		if got := f.target(env); got != f.slot(env, 1) {
			t.Errorf("%s -> %s", env, got)
		}
		if fi, err := os.Stat(f.link(env)); err != nil || !fi.IsDir() {
			t.Errorf("%s does not resolve: %v", env, err)
		}
	}
	rows, err := f.engine().Status()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.State != string(StateCurrent) || row.Slot != 1 || !strings.HasPrefix(row.Target, f.dataDir+"/") {
			t.Errorf("status row %+v", row)
		}
	}
	for env, res := range f.mustDeploy(f.engine()) {
		if res.Action != ActionUnchanged || res.Slot != 1 {
			t.Errorf("%s: %+v", env, res)
		}
	}
	if m := f.meta(f.envDir("main"), 1); m.State != StateCurrent {
		t.Errorf("main slot 1 reconciled to %s", m.State)
	}
}

func TestAbsoluteLinksAreAcceptedAndUpgraded(t *testing.T) {
	f := newFixture(t, newRemote(t, baseFiles))
	f.mustDeploy(f.engine())
	seedLink := filepath.Join(f.seedDir(), "current")
	for link, target := range map[string]string{f.link("main"): f.slot("main", 1), seedLink: slotDir(f.seedDir(), 1)} {
		tmp := link + ".abs"
		if err := os.Symlink(target, tmp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, link); err != nil {
			t.Fatal(err)
		}
	}

	rows, err := f.engine().Status()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.State != string(StateCurrent) || row.Slot != 1 {
			t.Errorf("status row %+v", row)
		}
	}
	for env, res := range f.mustDeploy(f.engine()) {
		if res.Action != ActionUnchanged || res.Slot != 1 {
			t.Errorf("%s: %+v", env, res)
		}
	}
	if got := f.target("main"); got != f.slot("main", 1) {
		t.Errorf("main -> %s", got)
	}
	if raw, _ := os.Readlink(seedLink); raw != "1" {
		t.Errorf("seed current -> %s", raw)
	}
}

func TestGCKeepsSlotLinkedRelatively(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	f.mustDeploy(f.engine())
	r.commit(map[string]string{"data/common.yaml": "---\nkey: two\n"})
	f.mustDeploy(f.engine())

	if err := os.Symlink(filepath.Join("..", "data", "main", "1"), filepath.Join(f.basedir, "alias")); err != nil {
		t.Fatal(err)
	}
	via := filepath.Join(t.TempDir(), "via")
	if err := os.Symlink(f.basedir, via); err != nil {
		t.Fatal(err)
	}
	f.cfg.Sources[0].Basedir = via
	f.clock = f.clock.Add(24 * time.Hour)
	if res := f.gc(f.engine()); len(res) != 1 || res[0].Env != SeedEnv+"/control" {
		t.Errorf("gc removed %+v", res)
	}
	for n := 1; n <= 2; n++ {
		if !exists(f.slot("main", n)) {
			t.Errorf("linked slot %d removed", n)
		}
	}
}

// symlinkBasedir points the source's basedir at a symlink whose lexical parent
// holds no data dir, so only the link's real directory resolves its targets.
func symlinkBasedir(t *testing.T, f *fixture) {
	t.Helper()
	deep := filepath.Join(t.TempDir(), "x", "deep")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	via := filepath.Join(deep, "via")
	if err := os.Symlink(f.basedir, via); err != nil {
		t.Fatal(err)
	}
	f.cfg.Sources[0].Basedir = via
}

func TestStatusResolvesTargetThroughSymlinkedBasedir(t *testing.T) {
	f := newFixture(t, newRemote(t, baseFiles))
	f.mustDeploy(f.engine())
	symlinkBasedir(t, f)

	rows, err := f.engine().Status()
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, row := range rows {
		if row.Env == "main" {
			found = true
			if row.State != string(StateCurrent) || row.Target != f.slot("main", 1) {
				t.Errorf("main row %+v", row)
			}
		}
	}
	if !found {
		t.Errorf("no main row in %+v", rows)
	}
}

func TestLinkTargetPathsResolveThroughSymlinkedBasedir(t *testing.T) {
	f := newFixture(t, newRemote(t, baseFiles))
	f.mustDeploy(f.engine())
	symlinkBasedir(t, f)

	targets, err := f.engine().linkTargets()
	if err != nil {
		t.Fatal(err)
	}
	targets.infos = nil
	if !targets.has(f.slot("main", 1)) {
		t.Errorf("path set %v misses %s", targets.paths, f.slot("main", 1))
	}
}

func TestRelTargetFallsBackToAbsoluteAtRoot(t *testing.T) {
	if got := relTarget("/etc/puppetlabs/code/environments/main", "/data/g10kng/main/1"); got != "/data/g10kng/main/1" {
		t.Errorf("relTarget = %s", got)
	}
	if got := relTarget("/srv/env/main", "/srv/data/main/1"); got != filepath.Join("..", "data", "main", "1") {
		t.Errorf("relTarget = %s", got)
	}
}
