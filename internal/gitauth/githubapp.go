package gitauth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	jwtBackdate = 60 * time.Second
	jwtLifetime = 9 * time.Minute
	maxBody     = 64 << 10
)

type tokenKey struct {
	api          string
	app, install int64
}

type tokenEntry struct {
	mu      sync.Mutex
	token   string
	expires time.Time
}

type installKey struct {
	api  string
	app  int64
	repo string
}

type installEntry struct {
	mu sync.Mutex
	id int64
}

// ParsePrivateKey accepts a PKCS#1 or PKCS#8 PEM-encoded RSA key.
func ParsePrivateKey(data []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("no PEM block found")
	}
	switch block.Type {
	case "RSA PRIVATE KEY":
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("key is %T, want RSA", k)
		}
		return rk, nil
	default:
		return nil, fmt.Errorf("unsupported PEM block %q", block.Type)
	}
}

func signJWT(key *rsa.PrivateKey, appID int64, now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	claims, err := json.Marshal(map[string]any{
		"iat": now.Add(-jwtBackdate).Unix(),
		"exp": now.Add(jwtLifetime).Unix(),
		"iss": strconv.FormatInt(appID, 10),
	})
	if err != nil {
		return "", err
	}
	signed := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signed + "." + enc.EncodeToString(sig), nil
}

func apiURL(a *App) string {
	if a.APIURL == "" {
		return DefaultAPIURL
	}
	return strings.TrimRight(a.APIURL, "/")
}

// appToken returns a cached installation token, minting one when absent or
// within refreshBefore of expiry. Concurrent callers for one installation
// share a single mint.
func (p *Provider) appToken(ctx context.Context, a *App, remote *url.URL) (string, error) {
	api := apiURL(a)
	install := a.InstallationID
	if install == 0 {
		var err error
		if install, err = p.installation(ctx, a, api, remote); err != nil {
			return "", err
		}
	}
	key := tokenKey{api: api, app: a.AppID, install: install}
	p.mu.Lock()
	e, ok := p.tokens[key]
	if !ok {
		e = &tokenEntry{}
		p.tokens[key] = e
	}
	p.mu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.token != "" && e.expires.Sub(p.now()) > refreshBefore {
		return e.token, nil
	}
	jwt, err := p.appJWT(a)
	if err != nil {
		return "", err
	}
	var resp struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	path := fmt.Sprintf("/app/installations/%d/access_tokens", install)
	if err := p.call(ctx, http.MethodPost, api+path, jwt, &resp); err != nil {
		return "", fmt.Errorf("github app %d: mint installation %d token: %w", a.AppID, install, err)
	}
	if resp.Token == "" || resp.ExpiresAt.IsZero() {
		return "", fmt.Errorf("github app %d: mint installation %d token: response lacks token or expires_at", a.AppID, install)
	}
	e.token, e.expires = resp.Token, resp.ExpiresAt
	return e.token, nil
}

// installation looks up the installation covering the remote's owner/repo.
func (p *Provider) installation(ctx context.Context, a *App, api string, remote *url.URL) (int64, error) {
	parts := strings.Split(strings.TrimSuffix(strings.Trim(remote.Path, "/"), ".git"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return 0, fmt.Errorf("github app %d: installation lookup: remote path %q is not /<owner>/<repo>", a.AppID, remote.Path)
	}
	key := installKey{api: api, app: a.AppID, repo: parts[0] + "/" + parts[1]}
	p.mu.Lock()
	e, ok := p.installs[key]
	if !ok {
		e = &installEntry{}
		p.installs[key] = e
	}
	p.mu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.id != 0 {
		return e.id, nil
	}
	jwt, err := p.appJWT(a)
	if err != nil {
		return 0, err
	}
	var resp struct {
		ID int64 `json:"id"`
	}
	path := "/repos/" + url.PathEscape(parts[0]) + "/" + url.PathEscape(parts[1]) + "/installation"
	if err := p.call(ctx, http.MethodGet, api+path, jwt, &resp); err != nil {
		return 0, fmt.Errorf("github app %d: installation lookup for %s: %w", a.AppID, key.repo, err)
	}
	if resp.ID == 0 {
		return 0, fmt.Errorf("github app %d: installation lookup for %s: response lacks id", a.AppID, key.repo)
	}
	e.id = resp.ID
	return e.id, nil
}

// appJWT reads the key on every mint so a rotated key file takes effect
// without a restart.
func (p *Provider) appJWT(a *App) (string, error) {
	data, err := os.ReadFile(a.PrivateKeyFile)
	if err != nil {
		return "", fmt.Errorf("github app %d: read private key: %w", a.AppID, err)
	}
	key, err := ParsePrivateKey(data)
	if err != nil {
		return "", fmt.Errorf("github app %d: parse private key %s: %w", a.AppID, a.PrivateKeyFile, err)
	}
	jwt, err := signJWT(key, a.AppID, p.now())
	if err != nil {
		return "", fmt.Errorf("github app %d: sign JWT: %w", a.AppID, err)
	}
	return jwt, nil
}

func (p *Provider) call(ctx context.Context, method, target, jwt string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "g10kng")
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		var msg struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &msg)
		if msg.Message != "" {
			return fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg.Message)
		}
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}
