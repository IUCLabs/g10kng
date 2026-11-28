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
	"os"
	"path/filepath"
	"strings"
	"sync"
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
