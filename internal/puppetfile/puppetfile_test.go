package puppetfile

import (
	"reflect"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want *Puppetfile
	}{
		{
			name: "empty",
			src:  "# nothing here\n\n",
			want: &Puppetfile{ModuleDir: "modules"},
		},
		{
			name: "forge and moduledir",
			src:  "forge 'forge.puppetlabs.com'\nmoduledir 'external_modules/'\n",
			want: &Puppetfile{Forge: "forge.puppetlabs.com", ModuleDir: "external_modules"},
		},
		{
			name: "forge modules in every spelling",
			src: `mod 'puppetlabs-stdlib', '9.7.0'
mod "puppetlabs/concat", "9.1.0" # trailing comment
mod 'puppet-yum', :latest
mod 'saz-sudo'
mod('thias-sysctl', '1.0.8')
`,
			want: &Puppetfile{ModuleDir: "modules", Modules: []Module{
				{Line: 1, Author: "puppetlabs", Name: "stdlib", Kind: KindForge, Version: "9.7.0"},
				{Line: 2, Author: "puppetlabs", Name: "concat", Kind: KindForge, Version: "9.1.0"},
				{Line: 3, Author: "puppet", Name: "yum", Kind: KindForge, Version: VersionLatest},
				{Line: 4, Author: "saz", Name: "sudo", Kind: KindForge},
				{Line: 5, Author: "thias", Name: "sysctl", Kind: KindForge, Version: "1.0.8"},
			}},
		},
		{
			name: "forge module with install_path",
			src:  "mod 'puppetlabs-apt', '10.0.1', :install_path => 'vendor'\n",
			want: &Puppetfile{ModuleDir: "modules", Modules: []Module{
				{Line: 1, Author: "puppetlabs", Name: "apt", Kind: KindForge, Version: "10.0.1", InstallPath: "vendor"},
			}},
		},
		{
			name: "multi-line git with hash rockets",
			src: `mod 'bind',
  :git => 'https://git.example.com/puppet-bind.git',
  :tag => '1.0'
`,
			want: &Puppetfile{ModuleDir: "modules", Modules: []Module{
				{Line: 1, Name: "bind", Kind: KindGit, Git: "https://git.example.com/puppet-bind.git", RefType: RefTag, Ref: "1.0"},
			}},
		},
		{
			name: "label syntax, braces and comments between lines",
			src: `mod 'acme/app', {
  # pinned
  git: 'https://example.com/app.git',
  commit: '0123456789abcdef0123456789abcdef01234567',

  install_path: 'site',
}
mod 'acme-lib', git: 'https://example.com/lib.git', ref: 'v2'
mod 'other',
  'git' => 'https://example.com/other.git', \
  'branch' => 'develop'
`,
			want: &Puppetfile{ModuleDir: "modules", Modules: []Module{
				{Line: 1, Author: "acme", Name: "app", Kind: KindGit, Git: "https://example.com/app.git", RefType: RefCommit, Ref: "0123456789abcdef0123456789abcdef01234567", InstallPath: "site"},
				{Line: 8, Author: "acme", Name: "lib", Kind: KindGit, Git: "https://example.com/lib.git", RefType: RefRef, Ref: "v2"},
				{Line: 9, Name: "other", Kind: KindGit, Git: "https://example.com/other.git", RefType: RefBranch, Ref: "develop"},
			}},
		},
		{
			name: "control branch with default",
			src: `mod 'hieradata', :git => 'https://example.com/h.git',
  :branch => :control_branch,
  :default_branch => 'main'
mod 'site', :git => 'https://example.com/s.git', :ref => :control_branch
`,
			want: &Puppetfile{ModuleDir: "modules", Modules: []Module{
				{Line: 1, Name: "hieradata", Kind: KindGit, Git: "https://example.com/h.git", RefType: RefBranch, ControlBranch: true, DefaultBranch: "main"},
				{Line: 4, Name: "site", Kind: KindGit, Git: "https://example.com/s.git", RefType: RefRef, ControlBranch: true},
			}},
		},
		{
			name: "git module without ref",
			src:  "mod 'x', :git => \"https://example.com/x.git\"\n",
			want: &Puppetfile{ModuleDir: "modules", Modules: []Module{
				{Line: 1, Name: "x", Kind: KindGit, Git: "https://example.com/x.git"},
			}},
		},
		{
			name: "escapes and CRLF",
			src:  "mod 'a-b',\r\n  :git => 'https://example.com/it\\'s.git'\r\n",
			want: &Puppetfile{ModuleDir: "modules", Modules: []Module{
				{Line: 1, Author: "a", Name: "b", Kind: KindGit, Git: "https://example.com/it's.git"},
			}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Parse(c.src)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got  %+v\nwant %+v", got, c.want)
			}
		})
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want string
	}{
		{"unknown statement", "mod 'a-b'\nsource 'x'\n", "line 2: unsupported statement \"source\""},
		{"ruby code", "x = 1\n", "line 1: unexpected character '='"},
		{"interpolation", "mod \"a-#{x}\"\n", "line 1: string interpolation is not supported"},
		{"unterminated string", "mod 'a-b\n", "unterminated string"},
		{"unknown option", "mod 'x', :git => 'u',\n  :svn => 'y'\n", "line 1: unsupported option :svn"},
		{"two refs", "mod 'x', :git => 'u', :tag => 'a', :branch => 'b'\n", "only one of"},
		{"forge without author", "mod 'stdlib', '1.0.0'\n", "needs an author"},
		{"git with version", "mod 'x', '1.0', :git => 'u'\n", "cannot take a version"},
		{"ref without git", "mod 'a-x', :tag => '1'\n", "without :git"},
		{"bad version", "mod 'a-x', :newest\n", "invalid version symbol :newest"},
		{"version after options", "mod 'a-x', :install_path => 'v', '1.0'\n", "version must come before options"},
		{"duplicate option", "mod 'x', :git => 'u', :git => 'v'\n", "given more than once"},
		{"bad name", "mod 'a-b.c'\n", "invalid module name"},
		{"absolute moduledir", "moduledir '/etc/puppetlabs/code/modules'\n", "must be a relative path"},
		{"traversing install_path", "mod 'x', :git => 'u', :install_path => '../x'\n", "must not contain a .. component"},
		{"git dir install_path", "mod 'x', :git => 'u', :install_path => '.git'\n", "inside the environment"},
		{"duplicate install dir", "mod 'a-x', '1.0.0'\nmod 'x', :git => 'u'\n", "line 2: module \"x\" installs to modules/x, already used by the module on line 1"},
		{"nested install dir", "mod 'a', :git => 'u'\nmod 'b', :git => 'v', :install_path => 'modules/a'\n", "line 2: module \"b\" installs to modules/a/b, which nests with modules/a of the module on line 1"},
		{"enclosing install dir", "mod 'acme-b', '1.0.0', :install_path => 'site/a'\nmod 'a', :git => 'u', :install_path => 'site'\n", "line 2: module \"a\" installs to site/a, which nests with site/a/b of the module on line 1"},
		{"moduledir after mod", "mod 'a-x', '1.0.0'\nmoduledir 'vendor'\n", "line 2: moduledir must come before any mod"},
		{"moduledir twice", "moduledir 'a'\nmoduledir 'b'\n", "line 2: moduledir is declared more than once"},
		{"empty git", "mod 'x', :git => ''\n", "must be a non-empty string"},
		{"control branch tag", "mod 'x', :git => 'u', :tag => :control_branch\n", ":tag must be a non-empty string"},
		{"default_branch alone", "mod 'x', :git => 'u', :default_branch => 'main'\n", ":default_branch only applies"},
		{"unclosed paren", "mod('a-b', '1.0'\n", "expected ')'"},
		{"trailing junk", "mod 'a-b' 'c'\n", "unexpected string"},
		{"dangling comma", "mod 'a-b',\n", "expected a string or symbol, got end of file"},
		{"block", "mod 'a-b' do\nend\n", "unexpected identifier \"do\""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := Parse(c.src)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want containing %q", err, c.want)
			}
		})
	}
}

func TestModuleDir(t *testing.T) {
	m := Module{Name: "bind"}
	if got := m.Dir("external_modules"); got != "external_modules/bind" {
		t.Errorf("Dir = %s", got)
	}
	m.InstallPath = "site"
	if got := m.Dir("external_modules"); got != "site/bind" {
		t.Errorf("Dir with install_path = %s", got)
	}
}

func TestSiblingPrefixDirsAreNotNested(t *testing.T) {
	src := "mod 'a', :git => 'u'\nmod 'ab', :git => 'v'\nmod 'acme-c', '1.0.0', :install_path => 'modules/ab_c'\n"
	if _, err := Parse(src); err != nil {
		t.Fatalf("Parse: %v", err)
	}
}
