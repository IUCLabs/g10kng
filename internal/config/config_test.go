package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const minimal = `
sources:
  puppet:
    remote: https://git.example.com/puppet.git
`

func TestParseDefaults(t *testing.T) {
	cfg, err := Parse([]byte(minimal))
	if err != nil {
		t.Fatal(err)
	}
	want := &Config{
		CacheDir: "/data/g10kng/.cache",
		Sources: []Source{{
			Name:    "puppet",
			Remote:  "https://git.example.com/puppet.git",
			Basedir: DefaultBasedir,
		}},
		Forge: Forge{BaseURL: DefaultForgeBaseURL},
		G10kng: G10kng{
			DataDir:           DefaultDataDir,
			RetiredRetention:  time.Hour,
			Workers:           8,
			SeedMode:          SeedModeHardlink,
			ModuleMode:        ModuleModeStore,
			PuppetserverFlush: PuppetserverFlush{URL: DefaultPuppetserverURL},
		},
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Errorf("got  %+v\nwant %+v", cfg, want)
	}
}

func TestParseFull(t *testing.T) {
	cfg, err := Parse([]byte(`
cachedir: /var/cache/r10k
forge:
  baseurl: https://forge.example.com
deploy:
  purge_levels: [deployment]
sources:
  puppet:
    remote: https://git.example.com/puppet.git
    basedir: /etc/puppetlabs/code/environments
    prefix: true
    invalid_branches: correct_and_warn
  hiera:
    remote: https://git.example.com/hiera.git
    basedir: /etc/puppetlabs/code/hiera
    prefix: data
  plain:
    remote: https://git.example.com/plain.git
    prefix: false
g10kng:
  data_dir: /srv/g10kng
  retired_retention: 30m
  workers: 4
  pre_hooks:
    - name: lint
      command: ["/bin/true"]
  post_hooks:
    - name: generate-types
      command: ["/opt/puppetlabs/bin/puppet", "generate", "types", "--environment", "{{env}}"]
      timeout: 2m
  puppetserver_flush:
    enabled: true
    url: https://puppet:8140
    cert: /etc/c.pem
    key: /etc/k.pem
    ca: /etc/ca.pem
`))
	if err != nil {
		t.Fatal(err)
	}
	wantSources := []Source{
		{Name: "puppet", Remote: "https://git.example.com/puppet.git", Basedir: DefaultBasedir, Prefix: "puppet"},
		{Name: "hiera", Remote: "https://git.example.com/hiera.git", Basedir: "/etc/puppetlabs/code/hiera", Prefix: "data"},
		{Name: "plain", Remote: "https://git.example.com/plain.git", Basedir: DefaultBasedir},
	}
	if !reflect.DeepEqual(cfg.Sources, wantSources) {
		t.Errorf("sources = %+v, want %+v", cfg.Sources, wantSources)
	}
	if cfg.CacheDir != "/var/cache/r10k" || cfg.Forge.BaseURL != "https://forge.example.com" {
		t.Errorf("cachedir/forge = %q/%q", cfg.CacheDir, cfg.Forge.BaseURL)
	}
	g := cfg.G10kng
	if g.DataDir != "/srv/g10kng" || g.RetiredRetention != 30*time.Minute || g.Workers != 4 {
		t.Errorf("g10kng = %+v", g)
	}
	if g.PreHooks[0].Timeout != DefaultHookTimeout {
		t.Errorf("pre hook timeout = %s, want default", g.PreHooks[0].Timeout)
	}
	if h := g.PostHooks[0]; h.Name != "generate-types" || h.Timeout != 2*time.Minute || len(h.Command) != 5 {
		t.Errorf("post hook = %+v", h)
	}
	want := PuppetserverFlush{Enabled: true, URL: "https://puppet:8140", Cert: "/etc/c.pem", Key: "/etc/k.pem", CA: "/etc/ca.pem"}
	if g.PuppetserverFlush != want {
		t.Errorf("flush = %+v", g.PuppetserverFlush)
	}
}

func TestParseRubySymbolKeys(t *testing.T) {
	cfg, err := Parse([]byte(`
:cachedir: '/etc/puppetlabs/code/.g10k/cachedir'
:sources:
  :unkin:
    remote: 'https://git.example.com/puppet-prod.git'
    basedir: '/etc/puppetlabs/code/environments'
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CacheDir != "/etc/puppetlabs/code/.g10k/cachedir" {
		t.Errorf("cachedir = %q", cfg.CacheDir)
	}
	if len(cfg.Sources) != 1 || cfg.Sources[0].Name != "unkin" || cfg.Sources[0].Remote == "" {
		t.Errorf("sources = %+v", cfg.Sources)
	}
}

func TestParseErrors(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want []string
	}{
		{"empty", ``, []string{"config is empty"}},
		{"not yaml", "sources: [", []string{"parse yaml"}},
		{"no sources", "cachedir: /x\n", []string{"at least one source"}},
		{"source without remote", "sources:\n  a:\n    basedir: /e\n", []string{"sources.a.remote is required"}},
		{"relative basedir", "sources:\n  a:\n    remote: r\n    basedir: envs\n", []string{"basedir must be absolute"}},
		{"prefix list", "sources:\n  a:\n    remote: r\n    prefix: [x]\n", []string{"sources.a.prefix"}},
		{"invalid duration", minimal + "g10kng:\n  retired_retention: soon\n", []string{"g10kng:", "line 6", "time.Duration"}},
		{"integer duration", minimal + "g10kng:\n  retired_retention: 3600\n", []string{"g10kng:", "line 6: cannot unmarshal !!int `3600` into time.Duration"}},
		{"negative duration", minimal + "g10kng:\n  retired_retention: -1h\n", []string{"retired_retention must not be negative"}},
		{"invalid hook timeout", minimal + "g10kng:\n  post_hooks:\n    - name: a\n      command: [x]\n      timeout: 5 minutes\n", []string{"g10kng:", "line 9: cannot unmarshal !!str `5 minutes` into time.Duration"}},
		{"unknown g10kng key", minimal + "g10kng:\n  data_dri: /x\n", []string{`line 6: unknown key "data_dri"`}},
		{"unknown hook key", minimal + "g10kng:\n  post_hooks:\n    - name: a\n      cmd: [x]\n", []string{`unknown key "cmd"`}},
		{"negative workers", minimal + "g10kng:\n  workers: -2\n", []string{"g10kng.workers must be positive, got -2"}},
		{"zero workers", minimal + "g10kng:\n  workers: 0\n", []string{"g10kng.workers must be positive, got 0"}},
		{"unknown module mode", minimal + "g10kng:\n  module_mode: copy\n", []string{`g10kng.module_mode must be "store" or "inline", got "copy"`}},
		{"unknown seed mode", minimal + "g10kng:\n  seed_mode: copy\n", []string{`g10kng.seed_mode must be "hardlink" or "checkout", got "copy"`}},
		{"sources not a mapping", "sources: [a]\n", []string{"sources: line 1: must be a mapping"}},
		{"duplicate source after symbol strip", "sources:\n  a:\n    remote: r\n  :a:\n    remote: s\n", []string{`sources: line 4: duplicate source "a"`}},
		{"shared basedir without prefix", "sources:\n  a:\n    remote: r\n  b:\n    remote: s\n", []string{`sources.b: shares basedir "/etc/puppetlabs/code/environments" and prefix "" with sources.a`}},
		{"shared basedir same prefix", "sources:\n  a:\n    remote: r\n    basedir: /e/\n    prefix: x\n  b:\n    remote: s\n    basedir: /e\n    prefix: x\n", []string{`sources.b: shares basedir "/e" and prefix "x" with sources.a`}},
		{"prefix true matches named prefix", "sources:\n  a:\n    remote: r\n    prefix: true\n  b:\n    remote: s\n    prefix: a\n", []string{`sources.b: shares basedir "/etc/puppetlabs/code/environments" and prefix "a" with sources.a`}},
		{"prefixes collide after sanitising", "sources:\n  a:\n    remote: r\n    basedir: /e\n    prefix: a-b\n  b:\n    remote: s\n    basedir: /e\n    prefix: a_b\n", []string{`sources.b: shares basedir "/e" and prefix "a_b" with sources.a`}},
		{"nested basedir", "sources:\n  a:\n    remote: r\n    basedir: /e\n  b:\n    remote: s\n    basedir: /e/sub/\n", []string{`sources.b: basedir "/e/sub/" is nested with basedir "/e" of sources.a`}},
		{"basedir under root", "sources:\n  a:\n    remote: r\n    basedir: /e\n  b:\n    remote: s\n    basedir: /\n", []string{`sources.b: basedir "/" is nested with basedir "/e" of sources.a`}},
		{"relative cachedir", minimal + "cachedir: rel\n", []string{`cachedir must be absolute, got "rel"`}},
		{"relative data_dir", minimal + "g10kng:\n  data_dir: data\n", []string{"data_dir must be absolute"}},
		{"hook without name or command", minimal + "g10kng:\n  pre_hooks:\n    - timeout: 1m\n", []string{"pre_hooks[0].name is required", "pre_hooks[0].command is required"}},
		{"duplicate hook names", minimal + "g10kng:\n  pre_hooks:\n    - {name: a, command: [x]}\n  post_hooks:\n    - {name: a, command: [y]}\n", []string{`post_hooks[0]: duplicate hook name "a"`}},
		{"unknown hook placeholder", minimal + "g10kng:\n  post_hooks:\n    - {name: a, command: [x, \"--env={{environment}}\", \"{{slot_dir}}\"]}\n", []string{"post_hooks[0].command: unknown placeholder {{environment}}"}},
		{"flush missing tls", minimal + "g10kng:\n  puppetserver_flush:\n    enabled: true\n", []string{"flush.cert is required", "flush.key is required", "flush.ca is required"}},
		{"flush plain http", minimal + "g10kng:\n  puppetserver_flush:\n    enabled: true\n    url: http://p:8140\n    cert: c\n    key: k\n    ca: a\n", []string{"url must be https"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.yaml))
			if err == nil {
				t.Fatal("expected error")
			}
			for _, w := range tt.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
		})
	}
}

func TestParseKeepsSourceOrder(t *testing.T) {
	cfg, err := Parse([]byte(`
sources:
  zulu:
    remote: z
    prefix: true
  alpha:
    remote: a
    prefix: true
  mike:
    remote: m
`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range cfg.Sources {
		got = append(got, s.Name)
	}
	if want := []string{"zulu", "alpha", "mike"}; !reflect.DeepEqual(got, want) {
		t.Errorf("source order = %v, want %v", got, want)
	}
}

func TestParseSharedBasedirDistinctPrefixes(t *testing.T) {
	cfg, err := Parse([]byte(`
sources:
  a:
    remote: r
    basedir: /e
    prefix: true
  b:
    remote: s
    basedir: /e
    prefix: other
  c:
    remote: t
    basedir: /e
`))
	if err != nil {
		t.Fatalf("distinct prefixes on a shared basedir should be allowed: %v", err)
	}
	if len(cfg.Sources) != 3 {
		t.Errorf("sources = %+v", cfg.Sources)
	}
}

func TestParseSiblingBasedirsWithSharedPrefix(t *testing.T) {
	if _, err := Parse([]byte("sources:\n  a:\n    remote: r\n    basedir: /e\n  b:\n    remote: s\n    basedir: /ee\n")); err != nil {
		t.Fatalf("sibling basedirs sharing a string prefix should be allowed: %v", err)
	}
}

func TestParseWorkersDefaultOnlyWhenAbsent(t *testing.T) {
	cfg, err := Parse([]byte(minimal + "g10kng:\n  data_dir: /srv/g\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.G10kng.Workers != DefaultWorkers {
		t.Errorf("workers = %d, want default %d", cfg.G10kng.Workers, DefaultWorkers)
	}
}

func TestParseIgnoresUnknownR10kKeys(t *testing.T) {
	_, err := Parse([]byte(minimal + "postrun: [/bin/true]\ngit:\n  provider: shellgit\n"))
	if err != nil {
		t.Fatalf("unknown r10k keys should be ignored: %v", err)
	}
}

func TestParseFlushDisabledNeedsNoTLS(t *testing.T) {
	if _, err := Parse([]byte(minimal + "g10kng:\n  puppetserver_flush:\n    enabled: false\n")); err != nil {
		t.Fatal(err)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "r10k.yaml")
	if err := os.WriteFile(path, []byte(minimal), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(filepath.Join(dir, "missing.yaml")); err == nil || !strings.Contains(err.Error(), "read config") {
		t.Errorf("missing file error = %v", err)
	}
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("cachedir: /x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(bad); err == nil || !strings.Contains(err.Error(), bad) {
		t.Errorf("invalid file error should name the path, got %v", err)
	}
}

func TestParseSeedMode(t *testing.T) {
	cfg, err := Parse([]byte(minimal + "g10kng:\n  seed_mode: checkout\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.G10kng.SeedMode != SeedModeCheckout {
		t.Errorf("seed_mode = %q, want checkout", cfg.G10kng.SeedMode)
	}
}

func TestParseModuleMode(t *testing.T) {
	cfg, err := Parse([]byte(minimal + "g10kng:\n  module_mode: inline\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.G10kng.ModuleMode != ModuleModeInline {
		t.Errorf("module_mode = %q, want inline", cfg.G10kng.ModuleMode)
	}
}
