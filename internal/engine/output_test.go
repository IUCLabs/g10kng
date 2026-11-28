package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/IUCLabs/g10kng/internal/config"
	"github.com/IUCLabs/g10kng/internal/logging"
)

var timeAttr = regexp.MustCompile(`(?m)^time=\S+ `)

// logLines returns the logged text lines without their timestamps.
func logLines(buf *bytes.Buffer) []string {
	out := timeAttr.ReplaceAllString(buf.String(), "")
	buf.Reset()
	return strings.Split(strings.TrimRight(out, "\n"), "\n")
}

func indexOf(t *testing.T, lines []string, substr string) int {
	t.Helper()
	for i, l := range lines {
		if strings.Contains(l, substr) {
			return i
		}
	}
	t.Fatalf("no line contains %q in:\n%s", substr, strings.Join(lines, "\n"))
	return -1
}

func outputFixture(t *testing.T) *fixture {
	t.Helper()
	r := newBranchedRemote(t)
	r.checkout("-b", "broken")
	r.commit(map[string]string{"data/broken.yaml": "---\n"})
	r.checkout("main")
	f := newFixture(t, r)
	f.cfg.G10kng.PostHooks = []config.Hook{shHook("generate-types", `test "$G10KNG_ENV" != broken || { echo line1; echo 'line2 "quoted"' >&2; exit 1; }`)}
	return f
}

func (f *fixture) outputEngine(log *slog.Logger) *Engine {
	e := f.engine(WithPostHooks(), WithLogger(log))
	e.elapsed = func(time.Time) time.Duration { return 1500 * time.Millisecond }
	return e
}

func TestDeployOutputText(t *testing.T) {
	f := outputFixture(t)
	var buf bytes.Buffer
	e := f.outputEngine(logging.New(&buf, logging.Text, slog.LevelInfo))

	_, err := e.Deploy(context.Background(), nil)
	if err == nil || err.Error() != "1 of 3 environments failed: broken" {
		t.Fatalf("err = %v", err)
	}
	lines := logLines(&buf)
	short := ShortSHA(f.remote.sha("main"))
	want := []string{
		`level=INFO msg="deploy started" sources=control envs=3 workers=4 module_mode=store seed_mode=hardlink`,
		`level=INFO msg="seed updated" source=control slot=1 sha=` + short + ` took=1.5s`,
		`level=ERROR msg="hook failed" env=broken slot=1 hook=generate-types took=1.5s err="exit status 1"`,
		`  | line1`,
		`  | line2 "quoted"`,
		`level=INFO msg=deployed env=main slot=1 sha=` + short + ` took=1.5s`,
		`level=INFO msg="deploy finished" deployed=2 restored=0 unchanged=0 failed=1 removed=0 collected=1 took=1.5s`,
	}
	for _, w := range want {
		indexOf(t, lines, w)
	}
	if !strings.HasPrefix(lines[0], `level=INFO msg="deploy started"`) || !strings.HasPrefix(lines[len(lines)-1], `level=INFO msg="deploy finished"`) {
		t.Errorf("run not framed by start and finish lines:\n%s", strings.Join(lines, "\n"))
	}
	if h := indexOf(t, lines, `msg="hook failed"`); !strings.HasPrefix(lines[h+1], "  | line1") || !strings.HasPrefix(lines[h+2], "  | line2") {
		t.Errorf("hook output does not follow its error line:\n%s", strings.Join(lines, "\n"))
	}
	indexOf(t, lines, `level=INFO msg="collected slot" env=broken slot=1 reason="failed build"`)
	all := strings.Join(lines, "\n")
	for _, bad := range []string{"seeded=", "output=", `msg="hook ran"`, f.remote.sha("main")} {
		if strings.Contains(all, bad) {
			t.Errorf("log contains %q:\n%s", bad, all)
		}
	}

	f.remote.commit(map[string]string{"data/common.yaml": "---\nkey: changed\n"})
	if _, err := e.Deploy(context.Background(), nil); err == nil {
		t.Fatal("broken env deployed")
	}
	lines = logLines(&buf)
	all = strings.Join(lines, "\n")
	d := indexOf(t, lines, `msg=deployed env=main slot=2 prev=1 sha=`+ShortSHA(f.remote.sha("main"))+` took=1.5s`)
	if strings.Contains(all, "state=retired") {
		t.Errorf("retirement logged separately from the deployed line:\n%s", all)
	}
	if fin := indexOf(t, lines, `msg="deploy finished" deployed=1 restored=0 unchanged=1 failed=1`); fin < d {
		t.Errorf("finish line before deployed line:\n%s", all)
	}
}

func TestDeployOutputDebugShowsFullSHA(t *testing.T) {
	f := outputFixture(t)
	var buf bytes.Buffer
	e := f.outputEngine(logging.New(&buf, logging.Text, slog.LevelDebug))
	_, _ = e.Deploy(context.Background(), []string{"main"})
	lines := logLines(&buf)
	indexOf(t, lines, `msg="building slot" env=main slot=1 branch=main sha=`+f.remote.sha("main"))
	indexOf(t, lines, `msg="hook ran" env=main slot=1 hook=generate-types took=1.5s`)
}

func TestDeployOutputJSONKeepsHookOutputField(t *testing.T) {
	f := outputFixture(t)
	var buf bytes.Buffer
	e := f.outputEngine(logging.New(&buf, logging.JSON, slog.LevelInfo))
	_, _ = e.Deploy(context.Background(), []string{"broken"})
	var found bool
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("not JSON: %q", line)
		}
		if rec["msg"] == "hook failed" {
			found = true
			if rec["output"] != "line1\nline2 \"quoted\"\n" || rec["env"] != "broken" {
				t.Errorf("hook failure record = %v", rec)
			}
		}
	}
	if !found {
		t.Errorf("no hook failure logged:\n%s", buf.String())
	}
}

func TestSlowHookLoggedAtInfo(t *testing.T) {
	f := newFixture(t, newRemote(t, baseFiles))
	f.cfg.G10kng.PostHooks = []config.Hook{shHook("slow", "true")}
	var buf bytes.Buffer
	e := f.engine(WithPostHooks(), WithLogger(logging.New(&buf, logging.Text, slog.LevelInfo)))
	e.elapsed = func(time.Time) time.Duration { return slowHook + time.Second }
	f.mustDeploy(e)
	indexOf(t, logLines(&buf), `level=INFO msg="hook ran" env=main slot=1 hook=slow took=31s`)
}

func TestDeployedLineListsChangedModules(t *testing.T) {
	f, srv := moduleFixture(t, config.ModuleModeStore, "mod 'puppetlabs-stdlib', '1.0.0'\nmod 'puppetlabs-concat', '1.0.0'\n")
	for _, r := range [][2]string{{"puppetlabs-stdlib", "1.0.0"}, {"puppetlabs-stdlib", "2.0.0"}, {"puppetlabs-concat", "1.0.0"}} {
		publish(t, srv, r[0], r[1])
	}
	var buf bytes.Buffer
	e := f.engine(WithModules(), WithLogger(logging.New(&buf, logging.Text, slog.LevelInfo)))
	e.elapsed = func(time.Time) time.Duration { return 1500 * time.Millisecond }
	f.mustDeploy(e)
	indexOf(t, logLines(&buf), `msg=deployed env=main slot=1 sha=`+ShortSHA(f.remote.sha("main"))+` took=1.5s modules_changed=2 modules=puppetlabs-stdlib@1.0.0,puppetlabs-concat@1.0.0`)

	f.remote.commit(map[string]string{"Puppetfile": "mod 'puppetlabs-stdlib', '2.0.0'\n"})
	f.mustDeploy(e)
	indexOf(t, logLines(&buf), `msg=deployed env=main slot=2 prev=1 sha=`+ShortSHA(f.remote.sha("main"))+` took=1.5s modules_changed=2 modules=puppetlabs-stdlib@2.0.0,-puppetlabs-concat`)

	f.remote.commit(map[string]string{"x": "y\n"})
	f.mustDeploy(e)
	lines := logLines(&buf)
	if l := lines[indexOf(t, lines, "msg=deployed env=main slot=3")]; !strings.HasSuffix(l, " modules_changed=0") {
		t.Errorf("unchanged modules line = %q", l)
	}
}

func TestModuleChanges(t *testing.T) {
	sha := strings.Repeat("a", 40)
	prev := []ModuleRecord{
		{Name: "stdlib", Path: "modules/stdlib", Type: ModuleForge, Version: "1.0.0"},
		{Name: "concat", Path: "modules/concat", Type: ModuleForge, Version: "1.0.0"},
		{Name: "gone", Path: "modules/gone", Type: ModuleForge, Version: "1.0.0"},
	}
	cur := []ModuleRecord{
		{Name: "stdlib", Path: "modules/stdlib", Type: ModuleForge, Version: "2.0.0"},
		{Name: "concat", Path: "modules/concat", Type: ModuleForge, Version: "1.0.0"},
		{Name: "bind", Path: "modules/bind", Type: ModuleGit, SHA: sha},
	}
	if n, list := moduleChanges(prev, cur); n != 3 || list != "stdlib@2.0.0,bind@aaaaaaaaaaaa,-gone" {
		t.Errorf("changes = %d %q", n, list)
	}
	if n, list := moduleChanges(cur, cur); n != 0 || list != "" {
		t.Errorf("no change = %d %q", n, list)
	}
	var many []ModuleRecord
	for _, c := range "abcdefg" {
		many = append(many, ModuleRecord{Name: string(c), Path: string(c), Version: "1"})
	}
	if n, list := moduleChanges(nil, many); n != 7 || list != "a@1,b@1,c@1,d@1,e@1,+2 more" {
		t.Errorf("capped = %d %q", n, list)
	}
}

func TestRunErrorSummarises(t *testing.T) {
	results := []Result{
		{Env: "a", Action: ActionDeployed},
		{Env: "b", Action: ActionFailed, Err: context.Canceled},
		{Env: "seed/control", Action: ActionDeployed},
		{Env: "*", Action: ActionFailed, Err: errBoom},
	}
	err := runError(results)
	if err == nil || err.Error() != "1 of 2 environments failed: b; *: boom" {
		t.Fatalf("err = %v", err)
	}
	if !errorsIs(err, context.Canceled) {
		t.Error("RunError does not unwrap to the env error")
	}
	if runError(results[:1]) != nil {
		t.Error("error without failures")
	}
}

var errBoom = errorString("boom")

type errorString string

func (e errorString) Error() string { return string(e) }

func errorsIs(err, target error) bool { return errors.Is(err, target) }

// assertFailuresLogged checks every failed result has an ERROR record for its env.
func assertFailuresLogged(t *testing.T, results []Result, buf *bytes.Buffer) {
	t.Helper()
	logged := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("not JSON: %q", line)
		}
		if env, ok := rec["env"].(string); ok && rec["level"] == "ERROR" && rec["err"] != nil {
			logged[env] = true
		}
	}
	buf.Reset()
	for _, r := range results {
		if r.Err != nil && !logged[r.Env] {
			t.Errorf("failure of %s not logged: %v", r.Env, r.Err)
		}
	}
}

func TestEveryFailureLogged(t *testing.T) {
	f := outputFixture(t)
	raw := "sources:\n  control:\n    remote: " + f.remote.dir + "\n    basedir: " + f.basedir +
		"\n  other:\n    remote: " + filepath.Join(t.TempDir(), "missing") + "\n    basedir: " + f.basedir + "\n    prefix: true\n" +
		"g10kng:\n  data_dir: " + f.dataDir + "\n  workers: 4\n"
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	cfg.G10kng.PostHooks = f.cfg.G10kng.PostHooks
	f.cfg = cfg
	if err := os.MkdirAll(filepath.Dir(f.seedDir()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.seedDir(), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	e := f.outputEngine(logging.New(&buf, logging.JSON, slog.LevelInfo))

	results, _ := e.Deploy(context.Background(), nil)
	failed := map[string]bool{}
	for _, r := range results {
		if r.Err != nil {
			failed[r.Env] = true
		}
	}
	for _, env := range []string{"*", "seed/control", "seed/other", "broken"} {
		if !failed[env] {
			t.Errorf("%s did not fail: %+v", env, results)
		}
	}
	assertFailuresLogged(t, results, &buf)

	if err := os.Remove(f.seedDir()); err != nil {
		t.Fatal(err)
	}
	gitT(t, f.remote.dir, "branch", "-D", "benvin/foo-bar")
	e.remove = func(string) error { return syscall.EACCES }
	results, _ = e.Deploy(context.Background(), nil)
	var removal bool
	for _, r := range results {
		removal = removal || (r.Env == "benvin_foo_bar" && errors.Is(r.Err, syscall.EACCES))
	}
	if !removal {
		t.Errorf("removal did not fail: %+v", results)
	}
	assertFailuresLogged(t, results, &buf)

	results, _ = e.Deploy(context.Background(), []string{"nope"})
	if len(results) == 0 {
		t.Fatal("no results")
	}
	assertFailuresLogged(t, results, &buf)
}
