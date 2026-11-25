package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/IUCLabs/g10kng/internal/config"
	"github.com/IUCLabs/g10kng/internal/forge/forgetest"
)

func newModuleRepo(t *testing.T, files map[string]string) *remote {
	t.Helper()
	return newRemote(t, files)
}

func publish(t *testing.T, srv *forgetest.Server, slug, version string) {
	t.Helper()
	srv.Add(slug, version, forgetest.Module(t, slug, version, map[string]string{
		"manifests/init.pp": "# " + slug + " " + version + "\n",
		"metadata.json":     `{"version":"` + version + `"}`,
	}))
}

// forModes runs fn once per module_mode.
func forModes(t *testing.T, fn func(t *testing.T, mode string)) {
	t.Helper()
	for _, mode := range []string{config.ModuleModeStore, config.ModuleModeInline} {
		t.Run(mode, func(t *testing.T) { fn(t, mode) })
	}
}

func moduleFixture(t *testing.T, mode, puppetfile string) (*fixture, *forgetest.Server) {
	t.Helper()
	srv := forgetest.New(t)
	files := map[string]string{}
	for k, v := range baseFiles {
		files[k] = v
	}
	files["Puppetfile"] = puppetfile
	f := newFixture(t, newRemote(t, files))
	f.cfg.Forge.BaseURL = srv.URL
	f.cfg.G10kng.ModuleMode = mode
	return f, srv
}

func (f *fixture) branch(name, puppetfile string) {
	f.t.Helper()
	f.remote.checkout("-b", name)
	f.remote.commit(map[string]string{"Puppetfile": puppetfile})
	f.remote.checkout("main")
}

func TestModulesGitAndForge(t *testing.T) {
	forModes(t, func(t *testing.T, mode string) {
		bind := newModuleRepo(t, map[string]string{"manifests/init.pp": "class bind { v1 }\n"})
		gitT(t, bind.dir, "tag", "1.0")
		bind.commit(map[string]string{"manifests/init.pp": "class bind { v2 }\n"})

		pf := "forge 'forge.puppetlabs.com'\nmoduledir 'external_modules'\n\n" +
			"mod 'puppetlabs-stdlib', '9.7.0'\n" +
			"mod 'bind',\n  :git => '" + bind.dir + "',\n  :tag => '1.0'\n"
		f, srv := moduleFixture(t, mode, pf)
		publish(t, srv, "puppetlabs-stdlib", "9.7.0")
		f.branch("benvin/foo-bar", pf+"# branch\n")

		f.mustDeploy(f.engine(WithModules()))

		seed := slotDir(f.seedDir(), 1)
		for _, env := range []string{"main", "benvin_foo_bar"} {
			slot := f.slot(env, 1)
			if got := readFile(t, filepath.Join(slot, "external_modules/stdlib/manifests/init.pp")); got != "# puppetlabs-stdlib 9.7.0\n" {
				t.Errorf("%s stdlib = %q", env, got)
			}
			if got := readFile(t, filepath.Join(slot, "external_modules/bind/manifests/init.pp")); got != "class bind { v1 }\n" {
				t.Errorf("%s bind = %q", env, got)
			}
			if exists(filepath.Join(slot, "external_modules/bind/.git")) {
				t.Errorf("%s bind has git metadata", env)
			}
			for _, p := range []string{"external_modules/stdlib/manifests/init.pp", "external_modules/bind/manifests/init.pp"} {
				if !sameInode(t, filepath.Join(seed, p), filepath.Join(slot, p)) {
					t.Errorf("%s %s not hardlinked from the seed", env, p)
				}
			}
		}
		want := []ModuleRecord{
			{Name: "puppetlabs-stdlib", Path: "external_modules/stdlib", Type: ModuleForge, Source: strings.TrimPrefix(srv.URL, "http://"), Version: "9.7.0"},
			{Name: "bind", Path: "external_modules/bind", Type: ModuleGit, Source: bind.dir, SHA: gitT(t, bind.dir, "rev-parse", "1.0^{commit}")},
		}
		if mode == config.ModuleModeStore {
			for i := range want {
				want[i].Store = storeKey(want[i])
			}
		}
		if got := f.meta(f.envDir("benvin_foo_bar"), 1).Modules; !reflect.DeepEqual(got, want) {
			t.Errorf("metadata modules = %+v\nwant %+v", got, want)
		}
		if n := srv.Hits("/v3/files/puppetlabs-stdlib-9.7.0.tar.gz"); n != 1 {
			t.Errorf("tarball downloaded %d times, want 1", n)
		}
	})
}

func TestModuleChangeLeavesSeedUntouched(t *testing.T) {
	forModes(t, func(t *testing.T, mode string) {
		bind := newModuleRepo(t, map[string]string{"manifests/init.pp": "class bind {}\n"})
		gitT(t, bind.dir, "tag", "1.0")
		gitMod := "mod 'bind', :git => '" + bind.dir + "', :tag => '1.0'\n"
		f, srv := moduleFixture(t, mode, "mod 'puppetlabs-stdlib', '1.0.0'\nmod 'puppetlabs-concat', '1.0.0'\n"+gitMod)
		for _, r := range [][2]string{{"puppetlabs-stdlib", "1.0.0"}, {"puppetlabs-stdlib", "2.0.0"}, {"puppetlabs-concat", "1.0.0"}, {"saz-sudo", "1.0.0"}} {
			publish(t, srv, r[0], r[1])
		}
		e := f.engine(WithModules())
		f.mustDeploy(e)

		seed := slotDir(f.seedDir(), 1)
		seedStdlib := filepath.Join(seed, "modules/stdlib/manifests/init.pp")
		before, err := os.Stat(seedStdlib)
		if err != nil {
			t.Fatal(err)
		}

		f.branch("benvin/foo-bar", "mod 'puppetlabs-stdlib', '2.0.0'\nmod 'saz-sudo', '1.0.0'\n"+gitMod)
		res := f.mustDeploy(e)
		if got := res["benvin_foo_bar"]; got.Action != ActionDeployed || got.Slot != 1 {
			t.Fatalf("result = %+v", got)
		}
		slot := f.slot("benvin_foo_bar", 1)

		if got := readFile(t, seedStdlib); got != "# puppetlabs-stdlib 1.0.0\n" {
			t.Errorf("seed stdlib rewritten: %q", got)
		}
		after, err := os.Stat(seedStdlib)
		if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
			t.Errorf("seed stdlib inode replaced or touched")
		}
		if got := readFile(t, filepath.Join(slot, "modules/stdlib/manifests/init.pp")); got != "# puppetlabs-stdlib 2.0.0\n" {
			t.Errorf("branch stdlib = %q", got)
		}
		if sameInode(t, seedStdlib, filepath.Join(slot, "modules/stdlib/manifests/init.pp")) {
			t.Error("changed module still shares the seed inode")
		}
		if !sameInode(t, filepath.Join(seed, "modules/bind/manifests/init.pp"), filepath.Join(slot, "modules/bind/manifests/init.pp")) {
			t.Error("unchanged git module not hardlinked from the seed")
		}
		if exists(filepath.Join(slot, "modules/concat")) {
			t.Error("removed module still in the branch slot")
		}
		if !exists(filepath.Join(seed, "modules/concat/manifests/init.pp")) || !exists(filepath.Join(f.slot("main", 1), "modules/concat/manifests/init.pp")) {
			t.Error("removing a module from the branch touched the seed or a sibling")
		}
		if got := readFile(t, filepath.Join(slot, "modules/sudo/manifests/init.pp")); got != "# saz-sudo 1.0.0\n" {
			t.Errorf("new module = %q", got)
		}
	})
}

func TestModulesControlBranch(t *testing.T) {
	forModes(t, func(t *testing.T, mode string) {
		hiera := newModuleRepo(t, map[string]string{"data/common.yaml": "branch: main\n"})
		hiera.checkout("-b", "benvin/foo-bar")
		hiera.commit(map[string]string{"data/common.yaml": "branch: foo\n"})
		hiera.checkout("main")

		mod := "mod 'hiera', :git => '" + hiera.dir + "',\n  :branch => :control_branch"
		f, _ := moduleFixture(t, mode, mod+",\n  :default_branch => 'main'\n")
		f.branch("benvin/foo-bar", mod+", default_branch: 'main'\n")
		f.branch("other", mod+", default_branch: 'main'\n")
		f.branch("nodefault", mod+"\n")

		res := f.deploy(f.engine(WithModules()))
		for env, want := range map[string]string{"main": "branch: main\n", "benvin_foo_bar": "branch: foo\n", "other": "branch: main\n"} {
			if res[env].Action != ActionDeployed {
				t.Errorf("%s: %+v", env, res[env])
				continue
			}
			if got := readFile(t, filepath.Join(f.slot(env, 1), "modules/hiera/data/common.yaml")); got != want {
				t.Errorf("%s hiera = %q, want %q", env, got, want)
			}
		}
		if r := res["nodefault"]; r.Action != ActionFailed || !strings.Contains(r.Err.Error(), `branch "nodefault" not found and no :default_branch set`) {
			t.Errorf("nodefault: %+v", r)
		}
		if exists(metaPath(f.envDir("nodefault"), 1)) || exists(f.link("nodefault")) {
			t.Error("failed module resolution wrote metadata or a link")
		}
	})
}

func TestMovedModuleRefRebuildsUnchangedControlSHA(t *testing.T) {
	forModes(t, func(t *testing.T, mode string) {
		lib := newModuleRepo(t, map[string]string{"manifests/init.pp": "v1\n"})
		f, srv := moduleFixture(t, mode, "mod 'lib', :git => '"+lib.dir+"', :branch => 'main'\nmod 'acme-pinned'\nmod 'acme-moving', :latest\n")
		publish(t, srv, "acme-pinned", "1.0.0")
		publish(t, srv, "acme-moving", "1.0.0")
		e := f.engine(WithModules())
		f.mustDeploy(e)
		if res := f.mustDeploy(e); res["main"].Action != ActionUnchanged {
			t.Fatalf("second deploy: %+v", res["main"])
		}

		lib.commit(map[string]string{"manifests/init.pp": "v2\n"})
		res := f.mustDeploy(e)
		if got := res["main"]; got.Action != ActionDeployed || got.Slot != 2 {
			t.Fatalf("after module push: %+v", got)
		}
		if got := readFile(t, filepath.Join(f.slot("main", 2), "modules/lib/manifests/init.pp")); got != "v2\n" {
			t.Errorf("lib = %q", got)
		}

		publish(t, srv, "acme-pinned", "2.0.0")
		publish(t, srv, "acme-moving", "2.0.0")
		res = f.mustDeploy(e)
		if got := res["main"]; got.Action != ActionDeployed || got.Slot != 3 {
			t.Fatalf("after forge release: %+v", got)
		}
		slot := f.slot("main", 3)
		if got := readFile(t, filepath.Join(slot, "modules/moving/manifests/init.pp")); got != "# acme-moving 2.0.0\n" {
			t.Errorf(":latest module = %q", got)
		}
		if got := readFile(t, filepath.Join(slot, "modules/pinned/manifests/init.pp")); got != "# acme-pinned 1.0.0\n" {
			t.Errorf("unversioned module moved: %q", got)
		}
		if n := srv.Hits("/v3/modules/acme-moving"); n != 4 {
			t.Errorf(":latest looked up %d times over 4 runs, want once per run", n)
		}
	})
}

func TestModulesFetchedOncePerRunInCheckoutMode(t *testing.T) {
	forModes(t, func(t *testing.T, mode string) {
		f, srv := moduleFixture(t, mode, "mod 'acme-app', :latest\n")
		f.cfg.G10kng.SeedMode = config.SeedModeCheckout
		publish(t, srv, "acme-app", "1.0.0")
		f.branch("b1", "mod 'acme-app', :latest\n# b1\n")
		f.branch("b2", "mod 'acme-app', :latest\n# b2\n")
		f.mustDeploy(f.engine(WithModules()))

		if n := srv.Hits("/v3/modules/acme-app"); n != 1 {
			t.Errorf(":latest resolved %d times, want 1", n)
		}
		if n := srv.Hits("/v3/files/acme-app-1.0.0.tar.gz"); n != 1 {
			t.Errorf("tarball downloaded %d times, want 1", n)
		}
		seedFile := filepath.Join(slotDir(f.seedDir(), 1), "modules/app/manifests/init.pp")
		for _, env := range []string{"main", "b1", "b2"} {
			p := filepath.Join(f.slot(env, 1), "modules/app/manifests/init.pp")
			if readFile(t, p) != "# acme-app 1.0.0\n" || sameInode(t, seedFile, p) != (mode == config.ModuleModeStore) {
				t.Errorf("%s module not materialised per %s mode", env, mode)
			}
		}
	})
}

func TestPathTraversalTarballFailsSlot(t *testing.T) {
	forModes(t, func(t *testing.T, mode string) {
		f, srv := moduleFixture(t, mode, "mod 'acme-app', '1.0.0'\n")
		publish(t, srv, "acme-app", "1.0.0")
		srv.Add("evil-mod", "1.0.0", forgetest.Tarball(t,
			forgetest.Entry{Name: "evil-mod-1.0.0/manifests/init.pp", Body: "x"},
			forgetest.Entry{Name: "evil-mod-1.0.0/../../../../escaped", Body: "pwned"},
		))
		f.branch("evil", "mod 'acme-app', '1.0.0'\nmod 'evil-mod', '1.0.0'\n")
		res := f.deploy(f.engine(WithModules()))

		if r := res["evil"]; r.Action != ActionFailed || !strings.Contains(r.Err.Error(), "escapes the module") {
			t.Fatalf("evil: %+v", r)
		}
		if exists(metaPath(f.envDir("evil"), 1)) || exists(f.link("evil")) {
			t.Error("rejected tarball produced metadata or a link")
		}
		if res["main"].Action != ActionDeployed {
			t.Errorf("main: %+v", res["main"])
		}
		_ = filepath.WalkDir(filepath.Dir(f.dataDir), func(p string, d os.DirEntry, err error) error {
			if err == nil && d.Name() == "escaped" {
				t.Errorf("tarball wrote %s", p)
			}
			return nil
		})
	})
}

func TestMissingModuleRefFailsSlot(t *testing.T) {
	forModes(t, func(t *testing.T, mode string) {
		lib := newModuleRepo(t, map[string]string{"x": "y\n"})
		f, _ := moduleFixture(t, mode, "")
		f.branch("bad", "mod 'lib', :git => '"+lib.dir+"', :tag => 'v9'\n")
		res := f.deploy(f.engine(WithModules()))
		if r := res["bad"]; r.Action != ActionFailed || !strings.Contains(r.Err.Error(), `module lib (Puppetfile line 1): tag "v9" not found`) {
			t.Fatalf("bad: %+v", r)
		}
		if res["main"].Action != ActionDeployed {
			t.Errorf("main: %+v", res["main"])
		}
	})
}

func TestModuleCommitAndRef(t *testing.T) {
	forModes(t, func(t *testing.T, mode string) {
		lib := newModuleRepo(t, map[string]string{"f": "one\n"})
		first := lib.sha("main")
		lib.checkout("-b", "side")
		side := lib.commit(map[string]string{"f": "side\n"})
		lib.checkout("main")
		gitT(t, lib.dir, "branch", "-D", "side")
		gitT(t, lib.dir, "config", "uploadpack.allowAnySHA1InWant", "true")
		lib.commit(map[string]string{"f": "two\n"})

		f, _ := moduleFixture(t, mode, "mod 'a', :git => '"+lib.dir+"', :commit => '"+first+"'\n"+
			"mod 'b', :git => '"+lib.dir+"', :ref => '"+side+"'\n"+
			"mod 'c', :git => '"+lib.dir+"', :ref => 'main'\n"+
			"mod 'd', :git => '"+lib.dir+"'\n")
		f.mustDeploy(f.engine(WithModules()))
		slot := f.slot("main", 1)
		for mod, want := range map[string]string{"a": "one\n", "b": "side\n", "c": "two\n", "d": "two\n"} {
			if got := readFile(t, filepath.Join(slot, "modules", mod, "f")); got != want {
				t.Errorf("module %s = %q, want %q", mod, got, want)
			}
		}
	})
}

func TestModulePathThroughSymlinkRefused(t *testing.T) {
	forModes(t, func(t *testing.T, mode string) {
		f, srv := moduleFixture(t, mode, "moduledir 'external'\nmod 'acme-app', '1.0.0'\n")
		publish(t, srv, "acme-app", "1.0.0")
		outside := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(f.remote.dir, "external")); err != nil {
			t.Fatal(err)
		}
		f.remote.commit(nil)
		res := f.deploy(f.engine(WithModules()))
		if r := res["main"]; r.Action != ActionFailed || !strings.Contains(r.Err.Error(), "crosses a symlink") {
			t.Fatalf("main: %+v", r)
		}
		if entries, _ := os.ReadDir(outside); len(entries) != 0 {
			t.Errorf("module written through the symlink: %v", entries)
		}
	})
}

func TestRedactURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://user:tok@git.example.com/a.git": "https://git.example.com/a.git",
		"https://git.example.com/a.git":          "https://git.example.com/a.git",
		"git@git.example.com:a/b.git":            "git@git.example.com:a/b.git",
		"/srv/git/a.git":                         "/srv/git/a.git",
	} {
		if got := redactURL(in); got != want {
			t.Errorf("redactURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPuppetfileForgeMismatchWarns(t *testing.T) {
	forModes(t, func(t *testing.T, mode string) {
		for _, c := range []struct {
			forge string
			warn  bool
		}{
			{"forge.example.org", true},
			{"FORGE_URL", false},
		} {
			t.Run(c.forge, func(t *testing.T) {
				f, srv := moduleFixture(t, mode, "")
				pf := "forge '" + strings.ReplaceAll(c.forge, "FORGE_URL", srv.URL) + "'\nmod 'puppetlabs-stdlib', '9.7.0'\n"
				f.remote.commit(map[string]string{"Puppetfile": pf})
				publish(t, srv, "puppetlabs-stdlib", "9.7.0")
				var buf bytes.Buffer
				f.mustDeploy(f.engine(WithModules(), WithLogger(slog.New(slog.NewTextHandler(&buf, nil)))))
				if got := strings.Contains(buf.String(), "Puppetfile forge differs"); got != c.warn {
					t.Errorf("warned = %v, want %v; log:\n%s", got, c.warn, buf.String())
				}
			})
		}
	})
}

func TestEachModuleReleasesSemaphoreOnError(t *testing.T) {
	e := &Engine{modSem: make(chan struct{}, 4)}
	idx := make([]int, 64)
	for i := range idx {
		idx[i] = i
	}
	for range 200 {
		err := e.eachModule(context.Background(), idx, func(context.Context, int) error { return errors.New("boom") })
		if err == nil {
			t.Fatal("eachModule swallowed the error")
		}
		if n := len(e.modSem); n != 0 {
			t.Fatalf("%d semaphore slots leaked", n)
		}
	}
}

func TestModuleDirOverlappingTrackedPathFailsSlot(t *testing.T) {
	forModes(t, func(t *testing.T, mode string) {
		f, srv := moduleFixture(t, mode, "mod 'acme-app', '1.0.0'\n")
		publish(t, srv, "acme-app", "1.0.0")
		for _, c := range []struct{ branch, puppetfile, file string }{
			{"under_moduledir", "mod 'acme-app', '1.0.0'\n", "modules/app/README"},
			{"install_path", "mod 'acme-app', '1.0.0'\nmod 'acme-x', '1.0.0', :install_path => 'site'\n", "site/x"},
		} {
			f.remote.checkout("-b", c.branch)
			f.remote.commit(map[string]string{"Puppetfile": c.puppetfile, c.file: "tracked\n"})
			f.remote.checkout("main")
		}
		publish(t, srv, "acme-x", "1.0.0")
		res := f.deploy(f.engine(WithModules()))
		for env, want := range map[string]string{
			"under_moduledir": "module app (Puppetfile line 1): modules/app holds modules/app/README tracked",
			"install_path":    "module x (Puppetfile line 2): site/x holds site/x tracked",
		} {
			if r := res[env]; r.Action != ActionFailed || !strings.Contains(r.Err.Error(), want) {
				t.Errorf("%s: %+v", env, r)
			}
			if exists(metaPath(f.envDir(env), 1)) || exists(f.link(env)) {
				t.Errorf("%s: overlapping module produced metadata or a link", env)
			}
		}
		if res["main"].Action != ActionDeployed {
			t.Errorf("main: %+v", res["main"])
		}
	})
}

func TestSeedLeftoverHoldingTrackedPathFailsSlot(t *testing.T) {
	forModes(t, func(t *testing.T, mode string) {
		f, srv := moduleFixture(t, mode, "mod 'acme-app', '1.0.0'\n")
		publish(t, srv, "acme-app", "1.0.0")
		f.remote.checkout("-b", "x")
		f.remote.commit(map[string]string{"Puppetfile": "# no modules\n", "modules/app/README": "tracked\n"})
		f.remote.checkout("main")
		res := f.deploy(f.engine(WithModules()))

		if mode == config.ModuleModeStore {
			if r := res["x"]; r.Action != ActionDeployed {
				t.Fatalf("x: %+v", r)
			}
			if got := readFile(t, filepath.Join(f.slot("x", 1), "modules/app/README")); got != "tracked\n" {
				t.Errorf("tracked file = %q", got)
			}
			if exists(filepath.Join(f.slot("x", 1), "modules/app/manifests")) {
				t.Error("seed module leaked into a slot that dropped it")
			}
		} else {
			if r := res["x"]; r.Action != ActionFailed || !strings.Contains(r.Err.Error(), "seed module dir modules/app holds modules/app/README tracked") {
				t.Fatalf("x: %+v", r)
			}
			if exists(metaPath(f.envDir("x"), 1)) || exists(f.link("x")) {
				t.Error("slot dropping a tracked file produced metadata or a link")
			}
		}
		if !exists(filepath.Join(slotDir(f.seedDir(), 1), "modules/app/manifests/init.pp")) {
			t.Error("seed module removed")
		}
		if res["main"].Action != ActionDeployed {
			t.Errorf("main: %+v", res["main"])
		}
	})
}

func TestUnreachableModuleKeepsUnchangedSlot(t *testing.T) {
	forModes(t, func(t *testing.T, mode string) {
		for _, c := range []struct {
			name, module string
			breakIt      func(lib *remote, srv *forgetest.Server)
		}{
			{"git", "lib", func(lib *remote, _ *forgetest.Server) {
				if err := os.Rename(lib.dir, lib.dir+".gone"); err != nil {
					t.Fatal(err)
				}
			}},
			{"forge", "moving", func(_ *remote, srv *forgetest.Server) { srv.Close() }},
		} {
			t.Run(c.name, func(t *testing.T) {
				lib := newModuleRepo(t, map[string]string{"manifests/init.pp": "v1\n"})
				f, srv := moduleFixture(t, mode, "mod 'lib', :git => '"+lib.dir+"', :branch => 'main'\nmod 'acme-moving', :latest\n")
				publish(t, srv, "acme-moving", "1.0.0")
				var buf bytes.Buffer
				e := f.engine(WithModules(), WithLogger(slog.New(slog.NewTextHandler(&buf, nil))))
				f.mustDeploy(e)
				c.breakIt(lib, srv)

				res := f.deploy(e)
				if r := res["main"]; r.Action != ActionUnchanged || r.Err != nil || r.Slot != 1 {
					t.Fatalf("unchanged control sha: %+v", r)
				}
				if f.target("main") != f.slot("main", 1) {
					t.Errorf("link moved to %s", f.target("main"))
				}
				log := buf.String()
				if !strings.Contains(log, "level=WARN") || !strings.Contains(log, "env=main") || !strings.Contains(log, "module="+c.module) {
					t.Errorf("no warning naming env and module; log:\n%s", log)
				}

				f.remote.commit(map[string]string{"data/common.yaml": "---\nkey: changed\n"})
				if r := f.deploy(e)["main"]; r.Action != ActionFailed || !strings.Contains(r.Err.Error(), "module "+c.module+" ") {
					t.Errorf("changed control sha: %+v", r)
				}
				if f.target("main") != f.slot("main", 1) {
					t.Errorf("link moved to %s after failed build", f.target("main"))
				}
			})
		}
	})
}

func TestEachModuleSharedSemaphoreBoundsConcurrency(t *testing.T) {
	const capacity = 3
	e := &Engine{modSem: make(chan struct{}, capacity)}
	idx := make([]int, 40)
	for i := range idx {
		idx[i] = i
	}
	var mu sync.Mutex
	running, peak := 0, 0
	fn := func(context.Context, int) error {
		mu.Lock()
		running++
		peak = max(peak, running)
		mu.Unlock()
		time.Sleep(time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		return nil
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if err := e.eachModule(context.Background(), idx, fn); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if peak > capacity {
		t.Errorf("peak concurrency %d exceeds semaphore capacity %d", peak, capacity)
	}
	if peak < 2 {
		t.Errorf("peak concurrency %d; calls never overlapped", peak)
	}
}

func TestEachModuleReturnsOnParentCancel(t *testing.T) {
	e := &Engine{modSem: make(chan struct{}, 2)}
	idx := make([]int, 20)
	for i := range idx {
		idx[i] = i
	}
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{}, len(idx))
	done := make(chan error, 1)
	go func() {
		done <- e.eachModule(ctx, idx, func(ctx context.Context, _ int) error {
			started <- struct{}{}
			<-ctx.Done()
			return ctx.Err()
		})
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("eachModule hung after parent cancel")
	}
	if n := len(e.modSem); n != 0 {
		t.Errorf("%d semaphore slots leaked", n)
	}
}

func TestModuleEntriesCreatedInPathOrder(t *testing.T) {
	forModes(t, func(t *testing.T, mode string) {
		names := []string{"zeta", "mu", "kappa", "eta", "delta", "alpha"}
		pf := "moduledir 'external_modules'\n"
		for _, n := range names {
			pf += "mod 'acme-" + n + "', '1.0.0'\n"
		}
		f, srv := moduleFixture(t, mode, pf)
		for _, n := range names {
			publish(t, srv, "acme-"+n, "1.0.0")
		}
		f.cfg.G10kng.Workers = 4
		e := f.engine(WithModules())
		var mu sync.Mutex
		var created []string
		record := func(dst string) {
			mu.Lock()
			created = append(created, dst)
			mu.Unlock()
		}
		e.symlink = func(oldname, newname string) error { record(newname); return os.Symlink(oldname, newname) }
		e.rename = func(oldpath, newpath string) error { record(newpath); return os.Rename(oldpath, newpath) }
		f.mustDeploy(e)

		sorted := slices.Clone(names)
		slices.Sort(sorted)
		slots := []string{slotDir(f.seedDir(), 1)}
		if mode == config.ModuleModeStore {
			slots = append(slots, f.slot("main", 1))
		}
		for _, slot := range slots {
			var got []string
			for _, p := range created {
				if rel, ok := strings.CutPrefix(p, slot+"/external_modules/"); ok {
					got = append(got, rel)
				}
			}
			if !slices.Equal(got, sorted) {
				t.Errorf("%s module entries created in order %v, want %v", slot, got, sorted)
			}
		}
	})
}

func TestSeededSlotRecreatesModuleSiblingsInPathOrder(t *testing.T) {
	cases := []struct {
		name, branchPF string
		want           []string
	}{
		{"add", "mod 'acme-alpha', '1.0.0'\nmod 'acme-zeta', '1.0.0'\nmod 'acme-beta', '1.0.0'\n", []string{"alpha", "beta", "zeta"}},
		{"bump", "mod 'acme-zeta', '1.0.0'\nmod 'acme-alpha', '2.0.0'\n", []string{"alpha", "zeta"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forModes(t, func(t *testing.T, mode string) {
				f, srv := moduleFixture(t, mode, "mod 'acme-zeta', '1.0.0'\nmod 'acme-alpha', '1.0.0'\n")
				for _, r := range [][2]string{{"acme-alpha", "1.0.0"}, {"acme-alpha", "2.0.0"}, {"acme-beta", "1.0.0"}, {"acme-zeta", "1.0.0"}} {
					publish(t, srv, r[0], r[1])
				}
				e := f.engine(WithModules())
				f.mustDeploy(e)

				var created []string
				e.symlink = func(oldname, newname string) error {
					created = append(created, newname)
					return os.Symlink(oldname, newname)
				}
				e.rename = func(oldpath, newpath string) error {
					created = append(created, newpath)
					return os.Rename(oldpath, newpath)
				}
				f.branch("benvin/foo-bar", tc.branchPF)
				f.mustDeploy(e)

				slot := f.slot("benvin_foo_bar", 1)
				var got []string
				for _, p := range created {
					if rel, ok := strings.CutPrefix(p, slot+"/modules/"); ok {
						got = append(got, rel)
					}
				}
				if !slices.Equal(got, tc.want) {
					t.Errorf("module entries created in order %v, want %v", got, tc.want)
				}
				for _, n := range tc.want {
					if !exists(filepath.Join(slot, "modules", n, "manifests/init.pp")) {
						t.Errorf("module %s missing from the branch slot", n)
					}
				}
				seed := slotDir(f.seedDir(), 1)
				if got := readFile(t, filepath.Join(seed, "modules/alpha/manifests/init.pp")); got != "# acme-alpha 1.0.0\n" {
					t.Errorf("seed alpha = %q", got)
				}
				if mode == config.ModuleModeInline {
					p := "modules/zeta/manifests/init.pp"
					if !sameInode(t, filepath.Join(seed, p), filepath.Join(slot, p)) {
						t.Error("re-placed zeta no longer hardlinked from the seed")
					}
				}
				entries, err := os.ReadDir(slot)
				if err != nil {
					t.Fatal(err)
				}
				for _, de := range entries {
					if strings.HasPrefix(de.Name(), moduleTmpPrefix) {
						t.Errorf("temp dir %s left in the slot", de.Name())
					}
				}
			})
		})
	}
}

func TestFailedSiblingReplaceLeavesCurrentSlots(t *testing.T) {
	f, srv := moduleFixture(t, config.ModuleModeInline, "mod 'acme-zeta', '1.0.0'\nmod 'acme-alpha', '1.0.0'\n")
	for _, r := range [][2]string{{"acme-alpha", "1.0.0"}, {"acme-alpha", "2.0.0"}, {"acme-zeta", "1.0.0"}} {
		publish(t, srv, r[0], r[1])
	}
	e := f.engine(WithModules())
	f.mustDeploy(e)

	e.rename = func(oldpath, newpath string) error {
		if strings.HasSuffix(newpath, "/modules/zeta") {
			return errors.New("injected")
		}
		return os.Rename(oldpath, newpath)
	}
	f.branch("benvin/foo-bar", "mod 'acme-zeta', '1.0.0'\nmod 'acme-alpha', '2.0.0'\n")
	if r := f.deploy(e)["benvin_foo_bar"]; r.Action != ActionFailed || !strings.Contains(fmt.Sprint(r.Err), "injected") {
		t.Fatalf("result = %+v", r)
	}
	for _, slot := range []string{slotDir(f.seedDir(), 1), f.slot("main", 1)} {
		for _, n := range []string{"alpha", "zeta"} {
			if got := readFile(t, filepath.Join(slot, "modules", n, "manifests/init.pp")); got != "# acme-"+n+" 1.0.0\n" {
				t.Errorf("%s %s = %q", slot, n, got)
			}
		}
	}
	matches, err := filepath.Glob(filepath.Join(f.envDir("benvin_foo_bar"), "*", moduleTmpPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Errorf("temp dirs left: %v", matches)
	}
}
