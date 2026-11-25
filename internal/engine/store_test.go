package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/IUCLabs/g10kng/internal/config"
)

func (f *fixture) storeDir() string { return filepath.Join(f.dataDir, storeDirName) }

// moduleLink returns the slot's module symlink target, failing unless the
// path is a relative symlink.
func moduleLink(t *testing.T, slot, rel string) string {
	t.Helper()
	p := filepath.Join(slot, rel)
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("%s is not a symlink", p)
	}
	target, err := os.Readlink(p)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.IsAbs(target) {
		t.Errorf("%s links to absolute %s", p, target)
	}
	return filepath.Clean(filepath.Join(filepath.Dir(p), target))
}

func storeEntries(t *testing.T, store string) []string {
	t.Helper()
	var out []string
	names, err := os.ReadDir(store)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		entries, err := os.ReadDir(filepath.Join(store, n.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			out = append(out, n.Name()+"/"+e.Name())
		}
	}
	return out
}

func TestStoreSharesOneReadOnlyEntryAcrossEnvs(t *testing.T) {
	bind := newModuleRepo(t, map[string]string{"manifests/init.pp": "class bind {}\n", "lib/x/y.rb": "y\n"})
	pf := "moduledir 'external_modules'\nmod 'puppetlabs-stdlib', '9.7.0'\nmod 'bind', :git => '" + bind.dir + "'\n"
	f, srv := moduleFixture(t, config.ModuleModeStore, pf)
	publish(t, srv, "puppetlabs-stdlib", "9.7.0")
	f.branch("b1", pf+"# b1\n")
	f.mustDeploy(f.engine(WithModules()))

	slots := []string{slotDir(f.seedDir(), 1), f.slot("main", 1), f.slot("b1", 1)}
	for _, mod := range []string{"external_modules/stdlib", "external_modules/bind"} {
		want := moduleLink(t, slots[0], mod)
		for _, slot := range slots[1:] {
			if got := moduleLink(t, slot, mod); got != want {
				t.Errorf("%s %s -> %s, want %s", slot, mod, got, want)
			}
			if fi, err := os.Lstat(filepath.Join(slot, "external_modules")); err != nil || !fi.IsDir() {
				t.Errorf("%s/external_modules is not a real dir", slot)
			}
		}
		if !strings.HasPrefix(want, f.storeDir()+"/") {
			t.Errorf("%s links outside the store: %s", mod, want)
		}
	}
	if got := len(storeEntries(t, f.storeDir())); got != 2 {
		t.Errorf("store holds %d entries, want 2", got)
	}
	meta := f.meta(f.envDir("b1"), 1)
	for _, r := range meta.Modules {
		if got := moduleLink(t, f.slot("b1", 1), r.Path); got != filepath.Join(f.storeDir(), r.Store) {
			t.Errorf("%s links %s, metadata records %s", r.Path, got, r.Store)
		}
	}

	entry := moduleLink(t, f.slot("main", 1), "external_modules/bind")
	err := filepath.WalkDir(entry, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0o222 != 0 {
			t.Errorf("%s is writable: %s", p, info.Mode())
		}
		if d.IsDir() && info.Mode().Perm()&0o555 != 0o555 {
			t.Errorf("%s is not traversable: %s", p, info.Mode())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if err := os.WriteFile(filepath.Join(f.slot("main", 1), "external_modules/bind/new.pp"), nil, 0o644); err == nil {
			t.Error("created a file inside a store entry")
		}
	}
}

func TestStoreModuleChangeSwapsOnlyThatSlot(t *testing.T) {
	f, srv := moduleFixture(t, config.ModuleModeStore, "mod 'puppetlabs-stdlib', '1.0.0'\nmod 'puppetlabs-concat', '1.0.0'\n")
	for _, v := range []string{"1.0.0", "2.0.0"} {
		publish(t, srv, "puppetlabs-stdlib", v)
	}
	publish(t, srv, "puppetlabs-concat", "1.0.0")
	e := f.engine(WithModules())
	f.mustDeploy(e)
	seed := slotDir(f.seedDir(), 1)
	seedStdlib := moduleLink(t, seed, "modules/stdlib")
	seedMeta := readFile(t, metaPath(f.seedDir(), 1))

	f.branch("b1", "mod 'puppetlabs-stdlib', '2.0.0'\nmod 'puppetlabs-concat', '1.0.0'\n")
	if got := f.mustDeploy(e)["b1"]; got.Action != ActionDeployed {
		t.Fatalf("b1 = %+v", got)
	}
	b1Stdlib := moduleLink(t, f.slot("b1", 1), "modules/stdlib")
	if b1Stdlib == seedStdlib {
		t.Fatal("changed module links the seed's entry")
	}
	if got := readFile(t, filepath.Join(b1Stdlib, "manifests/init.pp")); got != "# puppetlabs-stdlib 2.0.0\n" {
		t.Errorf("b1 stdlib = %q", got)
	}
	if moduleLink(t, f.slot("b1", 1), "modules/concat") != moduleLink(t, seed, "modules/concat") {
		t.Error("unchanged module not shared with the seed")
	}
	if moduleLink(t, seed, "modules/stdlib") != seedStdlib || moduleLink(t, f.slot("main", 1), "modules/stdlib") != seedStdlib {
		t.Error("seed or sibling link changed")
	}
	if got := readFile(t, metaPath(f.seedDir(), 1)); got != seedMeta {
		t.Error("seed metadata changed")
	}
	if got := readFile(t, filepath.Join(seedStdlib, "manifests/init.pp")); got != "# puppetlabs-stdlib 1.0.0\n" {
		t.Errorf("seed stdlib = %q", got)
	}
	if got := len(storeEntries(t, f.storeDir())); got != 3 {
		t.Errorf("store holds %d entries, want 3", got)
	}
}

func TestStoreLinksResolveAfterDataDirMoves(t *testing.T) {
	f, srv := moduleFixture(t, config.ModuleModeStore, "mod 'acme-app', '1.0.0'\n")
	publish(t, srv, "acme-app", "1.0.0")
	f.mustDeploy(f.engine(WithModules()))

	moved := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Rename(f.dataDir, moved); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Rename(moved, f.dataDir) })
	if got := readFile(t, filepath.Join(moved, "main/1/modules/app/manifests/init.pp")); got != "# acme-app 1.0.0\n" {
		t.Errorf("relocated module = %q", got)
	}
}

func TestModuleModeSwitchRebuilds(t *testing.T) {
	f, srv := moduleFixture(t, config.ModuleModeInline, "mod 'acme-app', '1.0.0'\n")
	publish(t, srv, "acme-app", "1.0.0")
	f.mustDeploy(f.engine(WithModules()))
	if exists(f.storeDir()) {
		t.Error("inline mode created the module store")
	}
	if fi, err := os.Lstat(filepath.Join(f.slot("main", 1), "modules/app")); err != nil || !fi.IsDir() {
		t.Fatal("inline module is not a real dir")
	}

	f.cfg.G10kng.ModuleMode = config.ModuleModeStore
	if got := f.mustDeploy(f.engine(WithModules()))["main"]; got.Action != ActionDeployed || got.Slot != 2 {
		t.Fatalf("switch to store: %+v", got)
	}
	moduleLink(t, f.slot("main", 2), "modules/app")

	f.cfg.G10kng.ModuleMode = config.ModuleModeInline
	if got := f.mustDeploy(f.engine(WithModules()))["main"]; got.Action != ActionRestored || got.Slot != 1 {
		t.Fatalf("switch back to inline: %+v", got)
	}
}

func TestBuildEntryRaceKeepsOneEntry(t *testing.T) {
	f := newFixture(t, newRemote(t, baseFiles))
	e := f.engine()
	var fills atomic.Int32
	fill := func(_ context.Context, dst string) error {
		fills.Add(1)
		time.Sleep(10 * time.Millisecond)
		return os.WriteFile(filepath.Join(dst, "f"), []byte("x"), 0o644)
	}
	const n = 8
	paths := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			p, err := e.buildEntry(context.Background(), "mod/git-0-abc", fill)
			if err != nil {
				t.Error(err)
			}
			paths[i] = p
		})
	}
	wg.Wait()
	for _, p := range paths {
		if p != filepath.Join(f.storeDir(), "mod/git-0-abc") {
			t.Errorf("entry path %q", p)
		}
	}
	if got := storeEntries(t, f.storeDir()); len(got) != 1 || got[0] != "mod/git-0-abc" {
		t.Errorf("store = %v", got)
	}
	if fills.Load() < 2 {
		t.Log("builds never overlapped")
	}
	if got := readFile(t, filepath.Join(f.storeDir(), "mod/git-0-abc/f")); got != "x" {
		t.Errorf("entry content = %q", got)
	}
}

func TestBuildEntryLosingRenameDiscardsTemp(t *testing.T) {
	f := newFixture(t, newRemote(t, baseFiles))
	e := f.engine()
	final := filepath.Join(f.storeDir(), "mod/forge-0-1_0_0")
	p, err := e.buildEntry(context.Background(), "mod/forge-0-1_0_0", func(_ context.Context, dst string) error {
		if err := os.MkdirAll(filepath.Join(final, "sub"), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(final, "sub/winner"), nil, 0o644); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, "loser"), nil, 0o644)
	})
	if err != nil || p != final {
		t.Fatalf("buildEntry = %q, %v", p, err)
	}
	if !exists(filepath.Join(final, "sub/winner")) || exists(filepath.Join(final, "loser")) {
		t.Error("lost race replaced the winning entry")
	}
	if got := storeEntries(t, f.storeDir()); len(got) != 1 {
		t.Errorf("temp left behind: %v", got)
	}
}

func TestFailedEntryBuildLeavesNoTemp(t *testing.T) {
	f := newFixture(t, newRemote(t, baseFiles))
	_, err := f.engine().buildEntry(context.Background(), "mod/git-0-abc", func(_ context.Context, dst string) error {
		_ = os.WriteFile(filepath.Join(dst, "half"), nil, 0o444)
		return errors.New("boom")
	})
	if err == nil {
		t.Fatal("fill error swallowed")
	}
	if got := storeEntries(t, f.storeDir()); len(got) != 0 {
		t.Errorf("store = %v", got)
	}
}

func readOnlyTree(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "a/b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a/b/f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := makeReadOnly(dir); err != nil {
		t.Fatal(err)
	}
}

func TestStaleStoreTempRemovedAtDeploy(t *testing.T) {
	f, srv := moduleFixture(t, config.ModuleModeStore, "mod 'acme-app', '1.0.0'\n")
	publish(t, srv, "acme-app", "1.0.0")
	stale := filepath.Join(f.storeDir(), "acme_app", storeTmpPrefix+"forge-x-1")
	readOnlyTree(t, stale)
	f.mustDeploy(f.engine(WithModules(), WithoutGC()))
	if exists(stale) {
		t.Error("stale store temp kept")
	}
}

func TestGCStoreKeepsReferencedAndRemovesExpired(t *testing.T) {
	f, srv := moduleFixture(t, config.ModuleModeStore, "mod 'acme-app', '1.0.0'\n")
	publish(t, srv, "acme-app", "1.0.0")
	publish(t, srv, "acme-app", "2.0.0")
	e := f.engine(WithModules())
	f.mustDeploy(e)
	oldEntry := moduleLink(t, f.slot("main", 1), "modules/app")

	f.clock = f.clock.Add(2 * time.Hour)
	f.remote.commit(map[string]string{"Puppetfile": "mod 'acme-app', '2.0.0'\n"})
	f.mustDeploy(e)
	newEntry := moduleLink(t, f.slot("main", 2), "modules/app")

	f.clock = f.clock.Add(30 * time.Minute)
	young, err := e.buildEntry(context.Background(), "orphan/forge-0-1", func(context.Context, string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	f.gc(e)
	if !exists(oldEntry) {
		t.Fatal("entry referenced by retired slots removed")
	}

	f.clock = f.clock.Add(30 * time.Minute)
	res := f.gc(e)
	if exists(f.slot("main", 1)) {
		t.Fatal("expired retired slot kept")
	}
	if exists(oldEntry) {
		t.Error("unreferenced expired entry kept")
	}
	if !exists(newEntry) || !exists(young) {
		t.Error("referenced or young entry removed")
	}
	collected := false
	for _, r := range res {
		if r.Kind == KindModule && r.Env == strings.TrimPrefix(oldEntry, f.storeDir()+"/") && r.Action == ActionCollected {
			collected = true
		}
	}
	if !collected {
		t.Errorf("results %+v lack the store entry", res)
	}
	if got := readFile(t, filepath.Join(f.target("main"), "modules/app/manifests/init.pp")); got != "# acme-app 2.0.0\n" {
		t.Errorf("live module = %q", got)
	}

	f.clock = f.clock.Add(2 * time.Hour)
	f.gc(e)
	if exists(young) {
		t.Error("expired orphan entry kept")
	}
}

func TestGCStoreKeepsEntryOfLinkedSlotWithoutMetadata(t *testing.T) {
	f, srv := moduleFixture(t, config.ModuleModeStore, "mod 'acme-app', '1.0.0'\n")
	publish(t, srv, "acme-app", "1.0.0")
	publish(t, srv, "acme-app", "2.0.0")
	e := f.engine(WithModules())
	f.mustDeploy(e)
	entry := moduleLink(t, f.slot("main", 1), "modules/app")
	f.remote.commit(map[string]string{"Puppetfile": "mod 'acme-app', '2.0.0'\n"})
	f.mustDeploy(e)

	if err := swapLink(f.link("main"), f.slot("main", 1)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(metaPath(f.envDir("main"), 1)); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(metaPath(f.seedDir(), 1)); err != nil {
		t.Fatal(err)
	}
	f.clock = f.clock.Add(24 * time.Hour)
	f.gc(e)
	if !exists(entry) {
		t.Error("entry of a linked slot without metadata removed")
	}
}

func TestGCStoreSurvivesCrashMidRemoval(t *testing.T) {
	f, srv := moduleFixture(t, config.ModuleModeStore, "mod 'acme-app', '1.0.0'\n")
	publish(t, srv, "acme-app", "1.0.0")
	e := f.engine(WithModules())
	f.mustDeploy(e)

	trash := filepath.Join(f.storeDir(), "acme_app", trashPrefix+"forge-dead-1_0_0")
	readOnlyTree(t, trash)
	f.gc(e)
	if exists(trash) {
		t.Error("half-removed entry kept")
	}
	if got := readFile(t, filepath.Join(f.target("main"), "modules/app/manifests/init.pp")); got != "# acme-app 1.0.0\n" {
		t.Errorf("live module = %q", got)
	}
}

func TestStoreKeyIsReadableAndDistinct(t *testing.T) {
	a := ModuleRecord{Name: "puppetlabs-stdlib", Type: ModuleForge, Source: "forgeapi.puppet.com", Version: "9.7.0"}
	if !strings.HasPrefix(storeKey(a), "puppetlabs_stdlib/forge-") || !strings.HasSuffix(storeKey(a), "-9_7_0") {
		t.Errorf("key = %q", storeKey(a))
	}
	for _, b := range []ModuleRecord{
		{Name: a.Name, Type: a.Type, Source: "forge.example.com", Version: a.Version},
		{Name: a.Name, Type: a.Type, Source: a.Source, Version: "9.7.1"},
		{Name: "puppetlabs_stdlib", Type: a.Type, Source: a.Source, Version: a.Version},
	} {
		if storeKey(b) == storeKey(a) {
			t.Errorf("%+v shares key with %+v", b, a)
		}
	}
	g := ModuleRecord{Name: "bind", Type: ModuleGit, Source: "https://git.example.com/bind.git", SHA: strings.Repeat("ab", 20)}
	if !strings.HasPrefix(storeKey(g), "bind/git-") || !strings.HasSuffix(storeKey(g), "-abababababab") {
		t.Errorf("git key = %q", storeKey(g))
	}
}
