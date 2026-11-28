// Package gitauth resolves HTTP credentials for git remotes from configured
// rules: GitHub App installation tokens or an external credential helper.
package gitauth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	DefaultAPIURL = "https://api.github.com"
	httpTimeout   = 30 * time.Second
	// refreshBefore renews a cached token this long before it expires, so a
	// token never lapses during a long fetch.
	refreshBefore = 5 * time.Minute
)

// Rule applies to remotes under Match (see ParseMatch). Exactly one of App
// and Helper is set.
type Rule struct {
	Match  string
	App    *App
	Helper []string
}

type App struct {
	AppID          int64
	InstallationID int64
	PrivateKeyFile string
	APIURL         string
}

type Provider struct {
	rules  []rule
	client *http.Client
	now    func() time.Time

	mu       sync.Mutex
	tokens   map[tokenKey]*tokenEntry
	installs map[installKey]*installEntry
}

type Option func(*Provider)

func withHTTPClient(c *http.Client) Option { return func(p *Provider) { p.client = c } }

func withClock(now func() time.Time) Option { return func(p *Provider) { p.now = now } }

type rule struct {
	Rule
	m Match
}

// Match is a parsed rule match: scheme and host:port compare exactly and the
// path is a directory prefix, so /team covers /team and /team/... but not
// /teamx.
type Match struct {
	scheme, host, path string
}

// ParseMatch parses a rule match URL. It must be https, or http to a loopback
// host, without credentials, query or fragment.
func ParseMatch(s string) (Match, error) {
	u, err := url.Parse(s)
	if err != nil {
		return Match{}, err
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return Match{}, errors.New("must be a URL prefix without credentials, query or fragment")
	}
	if err := checkSecure(u); err != nil {
		return Match{}, err
	}
	if badPath(u.Path) || ambiguousPath(u) {
		return Match{}, errors.New("path must not contain . or .. segments, an encoded / or a backslash")
	}
	return Match{scheme: u.Scheme, host: hostPort(u), path: strings.TrimRight(u.Path, "/") + "/"}, nil
}

// CheckAPIURL rejects a GitHub API URL that would send the app JWT in
// cleartext.
func CheckAPIURL(s string) error {
	u, err := url.Parse(s)
	if err != nil {
		return err
	}
	if u.Host == "" || u.User != nil {
		return errors.New("must be a URL without credentials")
	}
	return checkSecure(u)
}

func checkSecure(u *url.URL) error {
	switch {
	case u.Scheme == "https":
		return nil
	case u.Scheme == "http" && isLoopback(u.Hostname()):
		return nil
	default:
		return fmt.Errorf("must be https (http only to a loopback host), got scheme %q", u.Scheme)
	}
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func hostPort(u *url.URL) string {
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if (u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80") {
		port = ""
	}
	if port == "" {
		if strings.Contains(host, ":") {
			return "[" + host + "]"
		}
		return host
	}
	return net.JoinHostPort(host, port)
}

func badPath(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// ambiguousPath reports a path whose segments a server may split differently
// from the decoded form: an encoded slash or any backslash.
func ambiguousPath(u *url.URL) bool {
	return strings.Contains(strings.ToLower(u.EscapedPath()), "%2f") || strings.Contains(u.Path, `\`)
}

func (m Match) covers(u *url.URL) bool {
	if u.Scheme != m.scheme || hostPort(u) != m.host || badPath(u.Path) || ambiguousPath(u) {
		return false
	}
	p := u.Path
	if p == "" {
		p = "/"
	}
	return strings.HasPrefix(p, m.path) || p == strings.TrimSuffix(m.path, "/")
}

// New drops rules whose Match does not parse; config validation reports them.
func New(rules []Rule, opts ...Option) *Provider {
	var parsed []rule
	for _, r := range rules {
		if m, err := ParseMatch(r.Match); err == nil {
			parsed = append(parsed, rule{Rule: r, m: m})
		}
	}
	sort.SliceStable(parsed, func(i, j int) bool { return len(parsed[i].m.path) > len(parsed[j].m.path) })
	p := &Provider{
		rules:    parsed,
		client:   &http.Client{Timeout: httpTimeout, Transport: http.DefaultTransport.(*http.Transport).Clone()},
		now:      time.Now,
		tokens:   map[tokenKey]*tokenEntry{},
		installs: map[installKey]*installEntry{},
	}
	for _, o := range opts {
		o(p)
	}
	client := *p.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	p.client = &client
	return p
}

// match returns the longest-path rule covering an http(s) remote without an
// embedded password; an embedded username is dropped.
func (p *Provider) match(remote string) (*Rule, *url.URL) {
	if p == nil {
		return nil, nil
	}
	u, err := url.Parse(remote)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, nil
	}
	if _, ok := u.User.Password(); ok {
		return nil, nil
	}
	u.User = nil
	for i := range p.rules {
		if p.rules[i].m.covers(u) {
			return &p.rules[i].Rule, u
		}
	}
	return nil, nil
}

// Credentials returns the username and password for remote; ok is false when
// no rule matches. Errors never carry the secret.
func (p *Provider) Credentials(ctx context.Context, remote string) (username, password string, ok bool, err error) {
	r, u := p.match(remote)
	if r == nil {
		return "", "", false, nil
	}
	if r.App != nil {
		tok, err := p.appToken(ctx, r.App, u)
		if err != nil {
			return "", "", false, err
		}
		return "x-access-token", tok, true, nil
	}
	username, password, err = runHelper(ctx, r.Helper, u)
	if err != nil {
		return "", "", false, err
	}
	return username, password, true, nil
}
