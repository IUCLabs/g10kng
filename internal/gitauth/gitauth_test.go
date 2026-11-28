package gitauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/IUCLabs/g10kng/internal/gitauth/githubtest"
)

func writeFile(t *testing.T, name, body string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParsePrivateKeyFormats(t *testing.T) {
	key := githubtest.Key()
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"pkcs1": pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}),
		"pkcs8": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}),
	} {
		got, err := ParsePrivateKey(data)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !got.Equal(key) {
			t.Errorf("%s: parsed a different key", name)
		}
	}

	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalPKCS8PrivateKey(ec)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"ec":      pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER}),
		"garbage": []byte("not a key"),
		"cert":    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte{1}}),
	} {
		if _, err := ParsePrivateKey(data); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
}

func TestSignJWTClaimsAndSignature(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	jwt, err := signJWT(githubtest.Key(), 4242, now)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := githubtest.VerifyJWT(jwt, &githubtest.Key().PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	if claims.Iss != "4242" {
		t.Errorf("iss = %q", claims.Iss)
	}
	if claims.Iat != now.Unix()-60 {
		t.Errorf("iat = %d, want now-60", claims.Iat)
	}
	if lifetime := claims.Exp - now.Unix(); lifetime <= 0 || lifetime > 600 {
		t.Errorf("exp is %ds from now, want (0, 600]", lifetime)
	}

	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := githubtest.VerifyJWT(jwt, &other.PublicKey); err == nil {
		t.Error("JWT verified with an unrelated key")
	}
	parts := strings.Split(jwt, ".")
	forged := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"1","iat":0,"exp":9999999999}`))
	tampered := parts[0] + "." + forged + "." + parts[2]
	if _, err := githubtest.VerifyJWT(tampered, &githubtest.Key().PublicKey); err == nil {
		t.Error("tampered JWT verified")
	}
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newApp(t *testing.T, gh *githubtest.Server, installation int64) *App {
	return &App{AppID: gh.AppID, InstallationID: installation, PrivateKeyFile: githubtest.KeyFile(t), APIURL: gh.URL}
}

func TestAppTokenLooksUpInstallationOncePerRepo(t *testing.T) {
	gh := githubtest.New(t)
	gh.Installations["o/a"] = 77
	gh.Installations["o/b"] = 77
	p := New([]Rule{{Match: "https://github.com/o/", App: newApp(t, gh, 0)}}, withHTTPClient(gh.Client()))
	ctx := context.Background()

	for _, remote := range []string{"https://github.com/o/a.git", "https://github.com/o/a", "https://github.com/o/b.git"} {
		user, pass, ok, err := p.Credentials(ctx, remote)
		if err != nil || !ok {
			t.Fatalf("%s: ok=%v err=%v", remote, ok, err)
		}
		if user != "x-access-token" || pass != gh.TokenFor(77, 1) {
			t.Errorf("%s: creds = %s:%s", remote, user, pass)
		}
	}
	if got := gh.Lookups(); got != 2 {
		t.Errorf("installation lookups = %d, want 2 (one per repo)", got)
	}
	if got := gh.Mints(77); got != 1 {
		t.Errorf("mints = %d, want 1 shared across repos of one installation", got)
	}
}

func TestAppTokenExplicitInstallationSkipsLookup(t *testing.T) {
	gh := githubtest.New(t)
	p := New([]Rule{{Match: "https://github.com/", App: newApp(t, gh, 5)}}, withHTTPClient(gh.Client()))
	_, pass, _, err := p.Credentials(context.Background(), "https://github.com/x/y.git")
	if err != nil {
		t.Fatal(err)
	}
	if pass != gh.TokenFor(5, 1) || gh.Lookups() != 0 {
		t.Errorf("token = %q lookups = %d", pass, gh.Lookups())
	}
}

func TestAppTokenRefreshesNearExpiry(t *testing.T) {
	gh := githubtest.New(t)
	clk := &clock{now: time.Now().Truncate(time.Second)}
	gh.Now = clk.Now
	gh.TTL = time.Hour
	p := New([]Rule{{Match: "https://github.com/", App: newApp(t, gh, 9)}}, withHTTPClient(gh.Client()), withClock(clk.Now))
	get := func() string {
		t.Helper()
		_, pass, _, err := p.Credentials(context.Background(), "https://github.com/o/r.git")
		if err != nil {
			t.Fatal(err)
		}
		return pass
	}

	first := get()
	clk.Advance(54 * time.Minute)
	if got := get(); got != first || gh.Mints(9) != 1 {
		t.Fatalf("6m before expiry: token %q mints %d, want cached", got, gh.Mints(9))
	}
	clk.Advance(2 * time.Minute)
	if got := get(); got == first || got != gh.TokenFor(9, 2) {
		t.Fatalf("4m before expiry: token %q, want a fresh mint", got)
	}
}

func TestAppTokenConcurrentCallersShareOneMint(t *testing.T) {
	gh := githubtest.New(t)
	gh.Installations["o/r"] = 3
	gh.Delay = 50 * time.Millisecond
	p := New([]Rule{{Match: "https://github.com/", App: newApp(t, gh, 0)}}, withHTTPClient(gh.Client()))

	var wg sync.WaitGroup
	tokens := make([]string, 32)
	errs := make([]error, len(tokens))
	for i := range tokens {
		wg.Go(func() { _, tokens[i], _, errs[i] = p.Credentials(context.Background(), "https://github.com/o/r.git") })
	}
	wg.Wait()
	for i := range tokens {
		if errs[i] != nil || tokens[i] != gh.TokenFor(3, 1) {
			t.Fatalf("caller %d: token %q err %v", i, tokens[i], errs[i])
		}
	}
	if gh.Lookups() != 1 || gh.Mints(3) != 1 {
		t.Errorf("lookups = %d mints = %d, want 1 and 1", gh.Lookups(), gh.Mints(3))
	}
}

func TestAppTokenErrorsNameStage(t *testing.T) {
	gh := githubtest.New(t)
	gh.Installations["o/denied"] = 13
	gh.Deny[13] = true
	client := withHTTPClient(gh.Client())
	ctx := context.Background()
	cases := []struct {
		name, remote string
		app          *App
		want         string
	}{
		{"missing key", "https://github.com/o/r", &App{AppID: gh.AppID, InstallationID: 1, PrivateKeyFile: "/nonexistent/key.pem", APIURL: gh.URL}, "read private key"},
		{"bad key", "https://github.com/o/r", &App{AppID: gh.AppID, InstallationID: 1, PrivateKeyFile: writeFile(t, "k.pem", "junk", 0o600), APIURL: gh.URL}, "parse private key"},
		{"no installation", "https://github.com/o/missing.git", newApp(t, gh, 0), "installation lookup for o/missing: HTTP 404: Not Found"},
		{"bad repo path", "https://github.com/o", newApp(t, gh, 0), "installation lookup: remote path"},
		{"mint refused", "https://github.com/o/denied.git", newApp(t, gh, 0), "mint installation 13 token: HTTP 403: denied"},
		{"api down", "https://github.com/o/r", &App{AppID: gh.AppID, InstallationID: 1, PrivateKeyFile: githubtest.KeyFile(t), APIURL: "http://127.0.0.1:1"}, "mint installation 1 token"},
	}
	for _, tc := range cases {
		p := New([]Rule{{Match: "https://github.com/", App: tc.app}}, client)
		_, _, _, err := p.Credentials(ctx, tc.remote)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
			continue
		}
		if strings.Contains(err.Error(), "eyJ") || strings.Contains(err.Error(), "BEGIN") {
			t.Errorf("%s: error leaks a JWT or key: %v", tc.name, err)
		}
	}
}

func TestFailedMintIsRetried(t *testing.T) {
	gh := githubtest.New(t)
	gh.Deny[4] = true
	p := New([]Rule{{Match: "https://github.com/", App: newApp(t, gh, 4)}}, withHTTPClient(gh.Client()))
	if _, _, _, err := p.Credentials(context.Background(), "https://github.com/o/r"); err == nil {
		t.Fatal("denied mint succeeded")
	}
	gh.SetDeny(4, false)
	_, pass, _, err := p.Credentials(context.Background(), "https://github.com/o/r")
	if err != nil || pass != gh.TokenFor(4, 2) {
		t.Errorf("retry: token %q err %v", pass, err)
	}
}

// helperScript writes a credential helper that logs its argv and stdin and
// prints the given output.
func helperScript(t *testing.T, output string, exit int) (path, logPath string) {
	t.Helper()
	logPath = filepath.Join(t.TempDir(), "log")
	out := writeFile(t, "out", output, 0o600)
	body := fmt.Sprintf("#!/bin/sh\nprintf 'argv=%%s\\n' \"$*\" > %q\ncat >> %q\ncat %q\necho 'secret-on-stderr' >&2\nexit %d\n", logPath, logPath, out, exit)
	return writeFile(t, "helper", body, 0o755), logPath
}

func TestCredentialHelperProtocol(t *testing.T) {
	helper, log := helperScript(t, "username=bot\npassword=hunter2\nignored=x\n", 0)
	p := New([]Rule{{Match: "https://git.example.com:8443/", Helper: []string{helper, "--flag"}}})
	user, pass, ok, err := p.Credentials(context.Background(), "https://git.example.com:8443/team/repo.git")
	if err != nil || !ok || user != "bot" || pass != "hunter2" {
		t.Fatalf("creds = %q:%q ok=%v err=%v", user, pass, ok, err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	want := "argv=--flag get\nprotocol=https\nhost=git.example.com:8443\npath=team/repo.git\n\n"
	if string(data) != want {
		t.Errorf("helper saw:\n%q\nwant:\n%q", data, want)
	}
}

func TestCredentialHelperCRLFOutput(t *testing.T) {
	helper, _ := helperScript(t, "username=bot\r\npassword=hunter2\r\n", 0)
	p := New([]Rule{{Match: "https://git.example.com/", Helper: []string{helper}}})
	user, pass, _, err := p.Credentials(context.Background(), "https://git.example.com/r.git")
	if err != nil || user != "bot" || pass != "hunter2" {
		t.Errorf("creds = %q:%q err=%v", user, pass, err)
	}
}

func TestCredentialHelperFailures(t *testing.T) {
	failing, _ := helperScript(t, "password=leaked\n", 3)
	nopass, _ := helperScript(t, "username=bot\n", 0)
	for name, tc := range map[string]struct {
		helper, want string
	}{
		"exit status": {failing, "exit status 3"},
		"no password": {nopass, "no password returned"},
	} {
		p := New([]Rule{{Match: "https://git.example.com/", Helper: []string{tc.helper}}})
		_, _, _, err := p.Credentials(context.Background(), "https://git.example.com/r.git")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
			continue
		}
		if strings.Contains(err.Error(), "leaked") || strings.Contains(err.Error(), "secret-on-stderr") {
			t.Errorf("%s: error leaks helper output: %v", name, err)
		}
	}
}

func TestMatchLongestPrefixWins(t *testing.T) {
	short, _ := helperScript(t, "username=u\npassword=short\n", 0)
	long, _ := helperScript(t, "username=u\npassword=long\n", 0)
	p := New([]Rule{
		{Match: "https://git.example.com/", Helper: []string{short}},
		{Match: "https://git.example.com/team/", Helper: []string{long}},
	})
	for remote, want := range map[string]string{
		"https://git.example.com/team/repo.git":       "long",
		"https://git.example.com/other/repo.git":      "short",
		"https://git.example.com/teamx/repo.git":      "short",
		"https://user:pw@git.example.com/team/r.git":  "",
		"https://git@git.example.com/team/r.git":      "long",
		"ssh://git@git.example.com/team/r.git":        "",
		"https://elsewhere.example.com/team/repo.git": "",
		"/srv/git/team/repo.git":                      "",
	} {
		_, pass, ok, err := p.Credentials(context.Background(), remote)
		if err != nil {
			t.Fatalf("%s: %v", remote, err)
		}
		if pass != want || ok != (want != "") {
			t.Errorf("%s: password %q ok=%v, want %q", remote, pass, ok, want)
		}
	}
}

func TestNilProviderMatchesNothing(t *testing.T) {
	var p *Provider
	if _, _, ok, err := p.Credentials(context.Background(), "https://github.com/o/r"); ok || err != nil {
		t.Errorf("nil provider: ok=%v err=%v", ok, err)
	}
}

func TestMatchBoundaries(t *testing.T) {
	helper, _ := helperScript(t, "username=u\npassword=pw\n", 0)
	for _, tc := range []struct {
		match  string
		remote string
		want   bool
	}{
		{"https://git.example.com", "https://git.example.com/o/r.git", true},
		{"https://git.example.com", "https://git.example.com.evil/o/r.git", false},
		{"https://git.example.com", "https://git.example.com.evil.example/o/r.git", false},
		{"https://git.example.com/", "https://GIT.example.com/o/r.git", true},
		{"https://git.example.com/team", "https://git.example.com/team/r.git", true},
		{"https://git.example.com/team", "https://git.example.com/teamx/r.git", false},
		{"https://git.example.com/team/", "https://git.example.com/teamx/r.git", false},
		{"https://git.example.com/team/r.git", "https://git.example.com/team/r.git", true},
		{"https://git.example.com/team/r.git", "https://git.example.com/team/r.gitx", false},
		{"https://git.example.com/team", "https://git.example.com/team/../other/r.git", false},
		{"https://git.example.com/", "https://git.example.com:8443/o/r.git", false},
		{"https://git.example.com:8443/", "https://git.example.com/o/r.git", false},
		{"https://git.example.com:443/", "https://git.example.com/o/r.git", true},
		{"https://git.example.com/", "http://git.example.com/o/r.git", false},
		{"http://127.0.0.1:8080/", "https://127.0.0.1:8080/o/r.git", false},
		{"http://127.0.0.1:8080/", "http://127.0.0.1:8080/o/r.git", true},
		{"https://git.example.com/team/x/", "https://git.example.com/team%2Fx/r.git", false},
		{"https://git.example.com/team/x/", "https://git.example.com/team%2fx/r.git", false},
		{"https://git.example.com/team/", "https://git.example.com/team/x%2F..%2F..%2Fother/r.git", false},
		{"https://git.example.com/team/", "https://git.example.com/team%5Cx/r.git", false},
		{"https://git.example.com/", "https://git.example.com/team%5cx/r.git", false},
		{"https://git.example.com/team/", "https://git.example.com/team/r%20x.git", true},
	} {
		p := New([]Rule{{Match: tc.match, Helper: []string{helper}}})
		_, _, ok, err := p.Credentials(context.Background(), tc.remote)
		if err != nil || ok != tc.want {
			t.Errorf("match %s remote %s: ok=%v err=%v, want %v", tc.match, tc.remote, ok, err, tc.want)
		}
	}
}

func TestParseMatchRejects(t *testing.T) {
	for _, m := range []string{
		"http://git.example.com/",
		"ftp://git.example.com/",
		"git@github.com:",
		"https://u:p@git.example.com/",
		"https://git.example.com/?x=1",
		"https://git.example.com/#f",
		"https://git.example.com/a/../b",
		"https://git.example.com/a%2Fb/",
		"https://git.example.com/a%5Cb/",
		"/srv/git",
	} {
		if _, err := ParseMatch(m); err == nil {
			t.Errorf("%s: parsed", m)
		}
	}
	for _, m := range []string{"https://git.example.com", "http://localhost:3000/o", "http://[::1]:3000/"} {
		if _, err := ParseMatch(m); err != nil {
			t.Errorf("%s: %v", m, err)
		}
	}
}

func TestCheckAPIURL(t *testing.T) {
	for s, ok := range map[string]bool{
		"https://api.github.com":         true,
		"https://ghe.example.com/api/v3": true,
		"http://127.0.0.1:9000":          true,
		"http://api.github.com":          false,
		"https://u:p@api.github.com":     false,
		"api.github.com":                 false,
	} {
		if err := CheckAPIURL(s); (err == nil) != ok {
			t.Errorf("%s: err = %v, want ok=%v", s, err, ok)
		}
	}
}

func TestCredentialHelperRejectsInjection(t *testing.T) {
	helper, log := helperScript(t, "username=u\npassword=pw\n", 0)
	p := New([]Rule{{Match: "https://git.example.com/", Helper: []string{helper}}})
	for _, remote := range []string{
		"https://git.example.com/o/r%0Ahost=evil.example",
		"https://git.example.com/o/r%0D.git",
		"https://git.example.com/o/r%00.git",
	} {
		_, _, ok, err := p.Credentials(context.Background(), remote)
		if err == nil || ok || !strings.Contains(err.Error(), "newline or NUL") {
			t.Errorf("%s: ok=%v err=%v", remote, ok, err)
		}
	}
	if _, err := os.Stat(log); !os.IsNotExist(err) {
		t.Errorf("helper ran for an injecting remote: %v", err)
	}
}

func TestCredentialHelperTimeoutKillsChildren(t *testing.T) {
	oldTimeout, oldDelay := helperTimeout, helperWaitDelay
	helperTimeout, helperWaitDelay = 200*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { helperTimeout, helperWaitDelay = oldTimeout, oldDelay })
	dir := t.TempDir()
	pids := filepath.Join(dir, "pids")
	// One child stays in the helper's process group, one escapes it with
	// setsid; both hold stdout open.
	body := fmt.Sprintf("#!/bin/sh\nsleep 30 &\necho $! > %q\nsetsid sleep 30 &\necho $! >> %q\nsleep 30\n", pids, pids)
	helper := writeFile(t, "helper", body, 0o755)
	p := New([]Rule{{Match: "https://git.example.com/", Helper: []string{helper}}})

	start := time.Now()
	_, _, _, err := p.Credentials(context.Background(), "https://git.example.com/o/r.git")
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("helper returned after %s", took)
	}
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Errorf("err = %v", err)
	}
	var group, escaped int
	if _, err := fmt.Sscan(readPIDs(t, pids), &group, &escaped); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(escaped, syscall.SIGKILL) })
	deadline := time.Now().Add(2 * time.Second)
	for alive(group) {
		if time.Now().After(deadline) {
			t.Fatalf("in-group child %d survived the timeout", group)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func readPIDs(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// alive reports whether pid exists and is not a zombie awaiting its parent.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	_, rest, _ := strings.Cut(string(stat), ") ")
	return !strings.HasPrefix(rest, "Z")
}

func TestAppTokenRelooksUpGoneInstallation(t *testing.T) {
	gh := githubtest.New(t)
	gh.Installations["o/r"] = 21
	p := New([]Rule{{Match: "https://github.com/", App: newApp(t, gh, 0)}}, withHTTPClient(gh.Client()))
	ctx := context.Background()
	if _, pass, _, err := p.Credentials(ctx, "https://github.com/o/r.git"); err != nil || pass != gh.TokenFor(21, 1) {
		t.Fatalf("first: token %q err %v", pass, err)
	}

	gh.Reinstall("o/r", 22)
	p.tokens = map[tokenKey]*tokenEntry{}
	_, pass, _, err := p.Credentials(ctx, "https://github.com/o/r.git")
	if err != nil || pass != gh.TokenFor(22, 1) {
		t.Fatalf("after reinstall: token %q err %v", pass, err)
	}
	if gh.Lookups() != 2 {
		t.Errorf("lookups = %d, want 2", gh.Lookups())
	}

	gh.Reinstall("o/r", 23)
	gh.SetGone(23, true)
	p.tokens = map[tokenKey]*tokenEntry{}
	if _, _, _, err := p.Credentials(ctx, "https://github.com/o/r.git"); err == nil || !strings.Contains(err.Error(), "mint installation 23 token: HTTP 404") {
		t.Errorf("still gone: err = %v", err)
	}
	if gh.Lookups() != 3 {
		t.Errorf("lookups = %d, want 3: one retry per failure", gh.Lookups())
	}
}

func TestAPIRedirectIsNotFollowed(t *testing.T) {
	var followed atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed.Store(true)
	}))
	defer target.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer api.Close()
	app := &App{AppID: 1, InstallationID: 2, PrivateKeyFile: githubtest.KeyFile(t), APIURL: api.URL}
	p := New([]Rule{{Match: "https://github.com/", App: app}})
	_, _, _, err := p.Credentials(context.Background(), "https://github.com/o/r")
	if err == nil || !strings.Contains(err.Error(), "HTTP 307: refusing redirect") {
		t.Errorf("err = %v, want a refused redirect", err)
	}
	if followed.Load() {
		t.Error("API client followed the redirect")
	}
}
