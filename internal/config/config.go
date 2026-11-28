// Package config loads r10k.yaml plus the g10kng extension block.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/IUCLabs/g10kng/internal/gitauth"
	"go.yaml.in/yaml/v3"
)

const (
	DefaultPath              = "/etc/puppetlabs/r10k/r10k.yaml"
	DefaultBasedir           = "/etc/puppetlabs/code/environments"
	DefaultDataDir           = "/data/g10kng"
	DefaultRetiredRetention  = time.Hour
	DefaultWorkers           = 8
	DefaultHookTimeout       = 5 * time.Minute
	DefaultPuppetserverURL   = "https://localhost:8140"
	DefaultForgeBaseURL      = "https://forgeapi.puppet.com"
	defaultCacheDirComponent = ".cache"
)

// SeedMode selects how a slot is populated before the target sha is overlaid.
const (
	SeedModeHardlink = "hardlink"
	SeedModeCheckout = "checkout"
)

// ModuleMode selects how Puppetfile modules land in a slot.
const (
	ModuleModeStore  = "store"
	ModuleModeInline = "inline"
)

type Config struct {
	CacheDir string
	Sources  []Source
	Forge    Forge
	G10kng   G10kng
}

type Source struct {
	Name    string
	Remote  string
	Basedir string
	// Prefix is prepended to environment names as "<prefix>_"; empty disables it.
	Prefix string
}

type Forge struct {
	BaseURL string `yaml:"baseurl"`
}

type G10kng struct {
	DataDir           string            `yaml:"data_dir"`
	RetiredRetention  time.Duration     `yaml:"retired_retention"`
	Workers           int               `yaml:"workers"`
	SeedMode          string            `yaml:"seed_mode"`
	ModuleMode        string            `yaml:"module_mode"`
	PreHooks          []Hook            `yaml:"pre_hooks"`
	PostHooks         []Hook            `yaml:"post_hooks"`
	PuppetserverFlush PuppetserverFlush `yaml:"puppetserver_flush"`
	Credentials       []Credential      `yaml:"credentials"`
}

// Credential supplies HTTP credentials for remotes whose URL starts with Match.
type Credential struct {
	Match            string     `yaml:"match"`
	GitHubApp        *GitHubApp `yaml:"github_app"`
	CredentialHelper []string   `yaml:"credential_helper"`
}

type GitHubApp struct {
	AppID          int64  `yaml:"app_id"`
	InstallationID int64  `yaml:"installation_id"`
	PrivateKeyFile string `yaml:"private_key_file"`
	APIURL         string `yaml:"api_url"`
}

// HookVars are the {{name}} placeholders expanded in hook commands, each also
// exported to the hook as G10KNG_<NAME>.
var HookVars = []string{"env", "branch", "sha", "slot", "slot_dir", "source", "environmentpath"}

var hookPlaceholder = regexp.MustCompile(`\{\{([^{}]*)\}\}`)

type Hook struct {
	Name    string        `yaml:"name"`
	Command []string      `yaml:"command"`
	Timeout time.Duration `yaml:"timeout"`
}

type PuppetserverFlush struct {
	Enabled bool   `yaml:"enabled"`
	URL     string `yaml:"url"`
	Cert    string `yaml:"cert"`
	Key     string `yaml:"key"`
	CA      string `yaml:"ca"`
}

type rawConfig struct {
	CacheDir string    `yaml:"cachedir"`
	Sources  yaml.Node `yaml:"sources"`
	Forge    Forge     `yaml:"forge"`
	G10kng   yaml.Node `yaml:"g10kng"`
}

type rawSource struct {
	Remote  string    `yaml:"remote"`
	Basedir string    `yaml:"basedir"`
	Prefix  yaml.Node `yaml:"prefix"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes r10k.yaml. Unknown r10k keys are ignored (r10k has many this
// tool does not use); unknown keys inside the g10kng block are rejected.
func Parse(data []byte) (*Config, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	if len(doc.Content) == 0 {
		return nil, errors.New("config is empty")
	}
	stripSymbolKeys(&doc)

	var raw rawConfig
	if err := doc.Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}

	cfg := &Config{CacheDir: raw.CacheDir, Forge: raw.Forge}
	if err := decodeStrict(&raw.G10kng, &cfg.G10kng); err != nil {
		return nil, fmt.Errorf("g10kng: %w", err)
	}
	if !hasKey(&raw.G10kng, "workers") {
		cfg.G10kng.Workers = DefaultWorkers
	}

	sources, err := decodeSources(&raw.Sources)
	if err != nil {
		return nil, err
	}
	cfg.Sources = sources

	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// stripSymbolKeys turns Ruby-symbol mapping keys (":cachedir") into plain ones,
// since r10k accepts both spellings.
func stripSymbolKeys(n *yaml.Node) {
	if n.Kind == yaml.MappingNode {
		for i := 0; i < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind == yaml.ScalarNode {
				k.Value = strings.TrimPrefix(k.Value, ":")
			}
		}
	}
	for _, c := range n.Content {
		stripSymbolKeys(c)
	}
}

// decodeSources keeps document order: r10k resolves environment name
// collisions between sources by the order they are declared.
func decodeSources(n *yaml.Node) ([]Source, error) {
	if n.Kind == 0 || n.Tag == "!!null" {
		return nil, nil
	}
	if n.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("sources: line %d: must be a mapping", n.Line)
	}
	var out []Source
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		name := n.Content[i].Value
		if seen[name] {
			return nil, fmt.Errorf("sources: line %d: duplicate source %q", n.Content[i].Line, name)
		}
		seen[name] = true
		var rs rawSource
		if err := n.Content[i+1].Decode(&rs); err != nil {
			return nil, fmt.Errorf("sources.%s: %w", name, err)
		}
		prefix, err := resolvePrefix(name, &rs.Prefix)
		if err != nil {
			return nil, fmt.Errorf("sources.%s.prefix: %w", name, err)
		}
		out = append(out, Source{Name: name, Remote: rs.Remote, Basedir: rs.Basedir, Prefix: prefix})
	}
	return out, nil
}

func hasKey(n *yaml.Node, key string) bool {
	if n.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return true
		}
	}
	return false
}

func decodeStrict(n *yaml.Node, out *G10kng) error {
	if n.Kind == 0 {
		return nil
	}
	if err := checkKnownKeys(n, reflect.TypeOf(*out)); err != nil {
		return err
	}
	return n.Decode(out)
}

// checkKnownKeys rejects mapping keys with no matching yaml tag in t, so typos
// in the g10kng block fail loudly instead of silently using defaults.
func checkKnownKeys(n *yaml.Node, t reflect.Type) error {
	switch {
	case t.Kind() == reflect.Pointer:
		return checkKnownKeys(n, t.Elem())
	case t.Kind() == reflect.Slice && n.Kind == yaml.SequenceNode:
		for _, c := range n.Content {
			if err := checkKnownKeys(c, t.Elem()); err != nil {
				return err
			}
		}
	case t.Kind() == reflect.Struct && n.Kind == yaml.MappingNode:
		fields := map[string]reflect.Type{}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			fields[strings.Split(f.Tag.Get("yaml"), ",")[0]] = f.Type
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			ft, ok := fields[k.Value]
			if !ok {
				return fmt.Errorf("line %d: unknown key %q", k.Line, k.Value)
			}
			if err := checkKnownKeys(n.Content[i+1], ft); err != nil {
				return err
			}
		}
	}
	return nil
}

// resolvePrefix follows r10k: true uses the source name, false/absent disables
// it, any other string is used verbatim.
func resolvePrefix(source string, n *yaml.Node) (string, error) {
	if n.Kind == 0 || n.Tag == "!!null" {
		return "", nil
	}
	if n.Kind != yaml.ScalarNode {
		return "", errors.New("must be a boolean or string")
	}
	if n.Tag == "!!bool" {
		var b bool
		if err := n.Decode(&b); err != nil {
			return "", err
		}
		if b {
			return source, nil
		}
		return "", nil
	}
	return n.Value, nil
}

func (c *Config) applyDefaults() {
	g := &c.G10kng
	if g.DataDir == "" {
		g.DataDir = DefaultDataDir
	}
	if g.RetiredRetention == 0 {
		g.RetiredRetention = DefaultRetiredRetention
	}
	if g.SeedMode == "" {
		g.SeedMode = SeedModeHardlink
	}
	if g.ModuleMode == "" {
		g.ModuleMode = ModuleModeStore
	}
	for _, hooks := range [][]Hook{g.PreHooks, g.PostHooks} {
		for i := range hooks {
			if hooks[i].Timeout == 0 {
				hooks[i].Timeout = DefaultHookTimeout
			}
		}
	}
	for _, c := range g.Credentials {
		if c.GitHubApp != nil && c.GitHubApp.APIURL == "" {
			c.GitHubApp.APIURL = gitauth.DefaultAPIURL
		}
	}
	if g.PuppetserverFlush.URL == "" {
		g.PuppetserverFlush.URL = DefaultPuppetserverURL
	}
	if c.CacheDir == "" {
		c.CacheDir = filepath.Join(g.DataDir, defaultCacheDirComponent)
	}
	if c.Forge.BaseURL == "" {
		c.Forge.BaseURL = DefaultForgeBaseURL
	}
	for i := range c.Sources {
		if c.Sources[i].Basedir == "" {
			c.Sources[i].Basedir = DefaultBasedir
		}
	}
}

func (c *Config) Validate() error {
	var errs []error
	g := c.G10kng
	if len(c.Sources) == 0 {
		errs = append(errs, errors.New("sources: at least one source is required"))
	}
	owners := map[[2]string]string{}
	for i, s := range c.Sources {
		dir := filepath.Clean(s.Basedir)
		for _, o := range c.Sources[:i] {
			od := filepath.Clean(o.Basedir)
			if isWithin(dir, od) || isWithin(od, dir) {
				errs = append(errs, fmt.Errorf("sources.%s: basedir %q is nested with basedir %q of sources.%s", s.Name, s.Basedir, o.Basedir, o.Name))
			}
		}
		key := [2]string{dir, SanitizeEnvName(s.Prefix)}
		if other, ok := owners[key]; ok {
			errs = append(errs, fmt.Errorf("sources.%s: shares basedir %q and prefix %q with sources.%s, so environment names would collide", s.Name, s.Basedir, s.Prefix, other))
		} else {
			owners[key] = s.Name
		}
		if s.Remote == "" {
			errs = append(errs, fmt.Errorf("sources.%s.remote is required", s.Name))
		}
		if !filepath.IsAbs(s.Basedir) {
			errs = append(errs, fmt.Errorf("sources.%s.basedir must be absolute, got %q", s.Name, s.Basedir))
		}
	}
	if !filepath.IsAbs(c.CacheDir) {
		errs = append(errs, fmt.Errorf("cachedir must be absolute, got %q", c.CacheDir))
	}
	if !filepath.IsAbs(g.DataDir) {
		errs = append(errs, fmt.Errorf("g10kng.data_dir must be absolute, got %q", g.DataDir))
	}
	if g.RetiredRetention < 0 {
		errs = append(errs, fmt.Errorf("g10kng.retired_retention must not be negative, got %s", g.RetiredRetention))
	}
	if g.Workers < 1 {
		errs = append(errs, fmt.Errorf("g10kng.workers must be positive, got %d", g.Workers))
	}
	if g.SeedMode != SeedModeHardlink && g.SeedMode != SeedModeCheckout {
		errs = append(errs, fmt.Errorf("g10kng.seed_mode must be %q or %q, got %q", SeedModeHardlink, SeedModeCheckout, g.SeedMode))
	}
	if g.ModuleMode != ModuleModeStore && g.ModuleMode != ModuleModeInline {
		errs = append(errs, fmt.Errorf("g10kng.module_mode must be %q or %q, got %q", ModuleModeStore, ModuleModeInline, g.ModuleMode))
	}
	seen := map[string]bool{}
	for _, set := range []struct {
		kind  string
		hooks []Hook
	}{{"pre_hooks", g.PreHooks}, {"post_hooks", g.PostHooks}} {
		for i, h := range set.hooks {
			where := fmt.Sprintf("g10kng.%s[%d]", set.kind, i)
			if h.Name == "" {
				errs = append(errs, fmt.Errorf("%s.name is required", where))
			} else if seen[h.Name] {
				errs = append(errs, fmt.Errorf("%s: duplicate hook name %q", where, h.Name))
			}
			seen[h.Name] = true
			if len(h.Command) == 0 || h.Command[0] == "" {
				errs = append(errs, fmt.Errorf("%s.command is required", where))
			}
			for _, arg := range h.Command {
				for _, m := range hookPlaceholder.FindAllStringSubmatch(arg, -1) {
					if !slices.Contains(HookVars, m[1]) {
						errs = append(errs, fmt.Errorf("%s.command: unknown placeholder %s", where, m[0]))
					}
				}
			}
			if h.Timeout < 0 {
				errs = append(errs, fmt.Errorf("%s.timeout must not be negative, got %s", where, h.Timeout))
			}
		}
	}
	if f := g.PuppetserverFlush; f.Enabled {
		for k, v := range map[string]string{"cert": f.Cert, "key": f.Key, "ca": f.CA} {
			if v == "" {
				errs = append(errs, fmt.Errorf("g10kng.puppetserver_flush.%s is required when enabled", k))
			}
		}
		if !strings.HasPrefix(f.URL, "https://") {
			errs = append(errs, fmt.Errorf("g10kng.puppetserver_flush.url must be https, got %q", f.URL))
		}
	}
	errs = append(errs, validateCredentials(g.Credentials)...)
	sort.Slice(errs, func(i, j int) bool { return errs[i].Error() < errs[j].Error() })
	return errors.Join(errs...)
}

// isWithin reports whether dir lies strictly inside parent; both must be clean.
func isWithin(dir, parent string) bool {
	if dir == parent {
		return false
	}
	if !strings.HasSuffix(parent, string(filepath.Separator)) {
		parent += string(filepath.Separator)
	}
	return strings.HasPrefix(dir, parent)
}

func validateCredentials(creds []Credential) []error {
	var errs []error
	seen := map[string]bool{}
	for i, c := range creds {
		where := fmt.Sprintf("g10kng.credentials[%d]", i)
		if c.Match == "" {
			errs = append(errs, fmt.Errorf("%s.match is required", where))
		} else if !isHTTPURL(c.Match) {
			errs = append(errs, fmt.Errorf("%s.match must be an http(s) URL prefix without credentials, got %q", where, c.Match))
		} else if seen[c.Match] {
			errs = append(errs, fmt.Errorf("%s: duplicate match %q", where, c.Match))
		}
		seen[c.Match] = true
		switch {
		case c.GitHubApp != nil && len(c.CredentialHelper) > 0:
			errs = append(errs, fmt.Errorf("%s: github_app and credential_helper are mutually exclusive", where))
		case c.GitHubApp == nil && len(c.CredentialHelper) == 0:
			errs = append(errs, fmt.Errorf("%s: one of github_app or credential_helper is required", where))
		case len(c.CredentialHelper) > 0 && c.CredentialHelper[0] == "":
			errs = append(errs, fmt.Errorf("%s.credential_helper: command is empty", where))
		case c.GitHubApp != nil:
			errs = append(errs, validateGitHubApp(where+".github_app", c.GitHubApp)...)
		}
	}
	return errs
}

func validateGitHubApp(where string, a *GitHubApp) []error {
	var errs []error
	if a.AppID <= 0 {
		errs = append(errs, fmt.Errorf("%s.app_id is required", where))
	}
	if a.InstallationID < 0 {
		errs = append(errs, fmt.Errorf("%s.installation_id must not be negative, got %d", where, a.InstallationID))
	}
	if a.APIURL != "" && !isHTTPURL(a.APIURL) {
		errs = append(errs, fmt.Errorf("%s.api_url must be an http(s) URL, got %q", where, a.APIURL))
	}
	if a.PrivateKeyFile == "" {
		return append(errs, fmt.Errorf("%s.private_key_file is required", where))
	}
	data, err := os.ReadFile(a.PrivateKeyFile)
	if err != nil {
		return append(errs, fmt.Errorf("%s.private_key_file: %w", where, err))
	}
	if _, err := gitauth.ParsePrivateKey(data); err != nil {
		errs = append(errs, fmt.Errorf("%s.private_key_file %s: %w", where, a.PrivateKeyFile, err))
	}
	return errs
}

func isHTTPURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}

// GitAuthRules converts the credentials block for gitauth.New.
func (c *Config) GitAuthRules() []gitauth.Rule {
	var rules []gitauth.Rule
	for _, cr := range c.G10kng.Credentials {
		r := gitauth.Rule{Match: cr.Match, Helper: cr.CredentialHelper}
		if a := cr.GitHubApp; a != nil {
			r.App = &gitauth.App{AppID: a.AppID, InstallationID: a.InstallationID, PrivateKeyFile: a.PrivateKeyFile, APIURL: a.APIURL}
		}
		rules = append(rules, r)
	}
	return rules
}
