// Package gitauth resolves HTTP credentials for git remotes from configured
// rules: GitHub App installation tokens or an external credential helper.
package gitauth

import (
	"context"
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
	helperTimeout = 30 * time.Second
)

// Rule applies to every remote URL starting with Match. Exactly one of App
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
	rules  []Rule
	client *http.Client
	now    func() time.Time

	mu       sync.Mutex
	tokens   map[tokenKey]*tokenEntry
	installs map[installKey]*installEntry
}

type Option func(*Provider)

func withHTTPClient(c *http.Client) Option { return func(p *Provider) { p.client = c } }

func withClock(now func() time.Time) Option { return func(p *Provider) { p.now = now } }

func New(rules []Rule, opts ...Option) *Provider {
	sorted := append([]Rule(nil), rules...)
	sort.SliceStable(sorted, func(i, j int) bool { return len(sorted[i].Match) > len(sorted[j].Match) })
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = http.ProxyFromEnvironment
	p := &Provider{
		rules:    sorted,
		client:   &http.Client{Timeout: httpTimeout, Transport: transport},
		now:      time.Now,
		tokens:   map[tokenKey]*tokenEntry{},
		installs: map[installKey]*installEntry{},
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

// match returns the longest-prefix rule for an http(s) remote without
// embedded credentials.
func (p *Provider) match(remote string) (*Rule, *url.URL) {
	if p == nil {
		return nil, nil
	}
	u, err := url.Parse(remote)
	if err != nil || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, nil
	}
	for i := range p.rules {
		if strings.HasPrefix(remote, p.rules[i].Match) {
			return &p.rules[i], u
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
