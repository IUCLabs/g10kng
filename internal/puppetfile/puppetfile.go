// Package puppetfile parses the declarative subset of the Puppetfile Ruby DSL
// (forge, moduledir, mod) without evaluating Ruby.
package puppetfile

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

const DefaultModuleDir = "modules"

type Kind string

const (
	KindForge Kind = "forge"
	KindGit   Kind = "git"
)

type RefType string

const (
	RefNone   RefType = ""
	RefRef    RefType = "ref"
	RefTag    RefType = "tag"
	RefBranch RefType = "branch"
	RefCommit RefType = "commit"
)

// VersionLatest asks the Forge for the newest release on every deploy. An
// empty Version means "whatever is installed, else the newest".
const VersionLatest = "latest"

type Puppetfile struct {
	Forge     string
	ModuleDir string
	Modules   []Module
}

type Module struct {
	Line int
	// Name is the module's short name and its directory under the install path.
	Name string
	// Author is set for Forge modules and for git modules declared with one.
	Author  string
	Kind    Kind
	Version string

	Git     string
	RefType RefType
	Ref     string
	// ControlBranch tracks the environment's own branch, falling back to
	// DefaultBranch when the module repository lacks it.
	ControlBranch bool
	DefaultBranch string

	// InstallPath overrides the moduledir, relative to the environment root.
	InstallPath string
}

// Slug is the Forge "author-name" identifier.
func (m Module) Slug() string { return m.Author + "-" + m.Name }

// Dir is the module's directory relative to the environment root.
func (m Module) Dir(moduleDir string) string {
	if m.InstallPath != "" {
		return path.Join(m.InstallPath, m.Name)
	}
	return path.Join(moduleDir, m.Name)
}

type Error struct {
	Line int
	Msg  string
}

func (e *Error) Error() string { return fmt.Sprintf("line %d: %s", e.Line, e.Msg) }

var (
	namePart   = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	versionStr = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]*$`)
)

// ValidVersion reports whether v is a well-formed module version.
func ValidVersion(v string) bool { return versionStr.MatchString(v) }

type value struct {
	kind tokenKind
	text string
	line int
}

func (v value) describe() string { return token{kind: v.kind, text: v.text}.describe() }

type arg struct {
	key   string
	keyed bool
	val   value
}

// Parse reads a Puppetfile. Anything beyond the declarative subset fails with
// the offending line rather than being skipped.
func Parse(src string) (*Puppetfile, error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{toks: toks}
	pf := &Puppetfile{ModuleDir: DefaultModuleDir}
	seenForge, seenDir := false, false
	for {
		p.skipNewlines()
		t := p.next()
		if t.kind == tokEOF {
			break
		}
		if t.kind != tokIdent {
			return nil, &Error{Line: t.line, Msg: "expected a statement, got " + t.describe()}
		}
		args, err := p.args()
		if err != nil {
			return nil, err
		}
		switch t.text {
		case "forge":
			s, err := singleString(t, args, seenForge)
			if err != nil {
				return nil, err
			}
			pf.Forge, seenForge = s, true
		case "moduledir":
			s, err := singleString(t, args, seenDir)
			if err != nil {
				return nil, err
			}
			if len(pf.Modules) > 0 {
				return nil, &Error{Line: t.line, Msg: "moduledir must come before any mod"}
			}
			if err := checkRelPath(s); err != nil {
				return nil, &Error{Line: t.line, Msg: "moduledir " + err.Error()}
			}
			pf.ModuleDir, seenDir = path.Clean(s), true
		case "mod":
			m, err := module(t.line, args)
			if err != nil {
				return nil, err
			}
			pf.Modules = append(pf.Modules, m)
		default:
			return nil, &Error{Line: t.line, Msg: fmt.Sprintf("unsupported statement %q", t.text)}
		}
	}
	for i, m := range pf.Modules {
		dir := m.Dir(pf.ModuleDir)
		for _, prev := range pf.Modules[:i] {
			pdir := prev.Dir(pf.ModuleDir)
			switch {
			case dir == pdir:
				return nil, &Error{Line: m.Line, Msg: fmt.Sprintf("module %q installs to %s, already used by the module on line %d", m.Name, dir, prev.Line)}
			case within(dir, pdir), within(pdir, dir):
				return nil, &Error{Line: m.Line, Msg: fmt.Sprintf("module %q installs to %s, which nests with %s of the module on line %d", m.Name, dir, pdir, prev.Line)}
			}
		}
	}
	return pf, nil
}

// within reports whether p lies strictly below dir.
func within(p, dir string) bool { return strings.HasPrefix(p, dir+"/") }

func singleString(t token, args []arg, seen bool) (string, error) {
	if seen {
		return "", &Error{Line: t.line, Msg: t.text + " is declared more than once"}
	}
	if len(args) != 1 || args[0].keyed || args[0].val.kind != tokString {
		return "", &Error{Line: t.line, Msg: t.text + " takes exactly one string"}
	}
	return args[0].val.text, nil
}

func checkRelPath(p string) error {
	if p == "" || path.IsAbs(p) || strings.Contains(p, `\`) {
		return fmt.Errorf("%q must be a relative path", p)
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return fmt.Errorf("%q must not contain a .. component", p)
		}
	}
	if c := path.Clean(p); c == "." || c == ".git" || strings.HasPrefix(c, ".git/") {
		return fmt.Errorf("%q must name a directory inside the environment", p)
	}
	return nil
}

func module(line int, args []arg) (Module, error) {
	m := Module{Line: line}
	fail := func(format string, a ...any) (Module, error) {
		return Module{}, &Error{Line: line, Msg: fmt.Sprintf(format, a...)}
	}
	if len(args) == 0 || args[0].keyed || args[0].val.kind != tokString {
		return fail("mod needs a module name string first")
	}
	full := args[0].val.text
	if i := strings.IndexAny(full, "/-"); i >= 0 {
		m.Author, m.Name = full[:i], full[i+1:]
		if !namePart.MatchString(m.Author) {
			return fail("invalid module author in %q", full)
		}
	} else {
		m.Name = full
	}
	if !namePart.MatchString(m.Name) {
		return fail("invalid module name %q", full)
	}

	opts := map[string]value{}
	var keys []string
	positional := 0
	for _, a := range args[1:] {
		if !a.keyed {
			if len(opts) > 0 {
				return fail("version must come before options")
			}
			positional++
			if positional > 1 {
				return fail("unexpected extra argument %s", a.val.describe())
			}
			switch {
			case a.val.kind == tokSymbol && a.val.text == VersionLatest:
				m.Version = VersionLatest
			case a.val.kind == tokString && versionStr.MatchString(a.val.text):
				m.Version = a.val.text
			default:
				return fail("invalid version %s", a.val.describe())
			}
			continue
		}
		if _, dup := opts[a.key]; dup {
			return fail("option :%s given more than once", a.key)
		}
		opts[a.key] = a.val
		keys = append(keys, a.key)
	}

	str := func(key string) (string, error) {
		v := opts[key]
		if v.kind != tokString || v.text == "" {
			return "", &Error{Line: v.line, Msg: fmt.Sprintf(":%s must be a non-empty string, got %s", key, v.describe())}
		}
		return v.text, nil
	}
	for _, key := range keys {
		v := opts[key]
		var err error
		switch key {
		case "git":
			m.Git, err = str(key)
		case "install_path":
			m.InstallPath, err = str(key)
			if err == nil {
				if perr := checkRelPath(m.InstallPath); perr != nil {
					err = &Error{Line: v.line, Msg: ":install_path " + perr.Error()}
				}
				m.InstallPath = path.Clean(m.InstallPath)
			}
		case "default_branch":
			m.DefaultBranch, err = str(key)
		case "ref", "tag", "branch", "commit":
			if m.RefType != RefNone {
				return fail("only one of :ref, :tag, :branch or :commit may be given")
			}
			m.RefType = RefType(key)
			if (key == "ref" || key == "branch") && v.kind == tokSymbol && v.text == "control_branch" {
				m.ControlBranch = true
				continue
			}
			m.Ref, err = str(key)
		default:
			return fail("unsupported option :%s", key)
		}
		if err != nil {
			return Module{}, err
		}
	}

	if m.Git == "" {
		if m.RefType != RefNone || m.DefaultBranch != "" {
			return fail("module %q sets git options without :git", full)
		}
		if m.Author == "" {
			return fail("forge module %q needs an author (author-name)", full)
		}
		m.Kind = KindForge
		return m, nil
	}
	if positional > 0 {
		return fail("git module %q cannot take a version; use :ref, :tag, :branch or :commit", full)
	}
	if m.DefaultBranch != "" && !m.ControlBranch {
		return fail(":default_branch only applies with :branch => :control_branch")
	}
	m.Kind = KindGit
	return m, nil
}

type parser struct {
	toks []token
	pos  int
}

func (p *parser) peek() token { return p.toks[p.pos] }

func (p *parser) next() token {
	t := p.toks[p.pos]
	if t.kind != tokEOF {
		p.pos++
	}
	return t
}

func (p *parser) skipNewlines() {
	for p.peek().kind == tokNewline {
		p.pos++
	}
}

func (p *parser) expect(k tokenKind) (token, error) {
	t := p.next()
	if t.kind != k {
		return t, &Error{Line: t.line, Msg: fmt.Sprintf("expected %s, got %s", k, t.describe())}
	}
	return t, nil
}

// args parses a call's arguments, either bare up to the end of the line or
// wrapped in parentheses. Commas, arrows and braces continue onto new lines.
func (p *parser) args() ([]arg, error) {
	parens := false
	if p.peek().kind == tokLParen {
		p.next()
		parens = true
	}
	var out []arg
	end := func() bool {
		k := p.peek().kind
		if parens {
			return k == tokRParen
		}
		return k == tokNewline || k == tokEOF
	}
	if parens {
		p.skipNewlines()
	}
	for !end() {
		if p.peek().kind == tokLBrace {
			open := p.next()
			for {
				p.skipNewlines()
				if p.peek().kind == tokRBrace {
					p.next()
					break
				}
				a, err := p.pair()
				if err != nil {
					return nil, err
				}
				out = append(out, a)
				p.skipNewlines()
				switch p.peek().kind {
				case tokComma:
					p.next()
				case tokRBrace:
				default:
					return nil, &Error{Line: open.line, Msg: "unterminated hash: expected ',' or '}', got " + p.peek().describe()}
				}
			}
		} else {
			a, err := p.argument()
			if err != nil {
				return nil, err
			}
			out = append(out, a)
		}
		if p.peek().kind != tokComma {
			break
		}
		p.next()
		p.skipNewlines()
		if !parens && end() {
			return nil, &Error{Line: p.peek().line, Msg: "expected a string or symbol, got " + p.peek().describe()}
		}
	}
	if parens {
		p.skipNewlines()
		if _, err := p.expect(tokRParen); err != nil {
			return nil, err
		}
	}
	if k := p.peek().kind; k != tokNewline && k != tokEOF {
		return nil, &Error{Line: p.peek().line, Msg: "unexpected " + p.peek().describe()}
	}
	return out, nil
}

func (p *parser) argument() (arg, error) {
	if p.peek().kind == tokLabel {
		return p.pair()
	}
	v, err := p.value()
	if err != nil {
		return arg{}, err
	}
	if p.peek().kind != tokArrow {
		return arg{val: v}, nil
	}
	p.next()
	p.skipNewlines()
	val, err := p.value()
	if err != nil {
		return arg{}, err
	}
	return arg{key: v.text, keyed: true, val: val}, nil
}

func (p *parser) pair() (arg, error) {
	if t := p.peek(); t.kind == tokLabel {
		p.next()
		p.skipNewlines()
		v, err := p.value()
		if err != nil {
			return arg{}, err
		}
		return arg{key: t.text, keyed: true, val: v}, nil
	}
	a, err := p.argument()
	if err != nil {
		return arg{}, err
	}
	if !a.keyed {
		return arg{}, &Error{Line: a.val.line, Msg: "expected key => value, got " + a.val.describe()}
	}
	return a, nil
}

func (p *parser) value() (value, error) {
	t := p.next()
	if t.kind != tokString && t.kind != tokSymbol {
		return value{}, &Error{Line: t.line, Msg: "expected a string or symbol, got " + t.describe()}
	}
	return value(t), nil
}
