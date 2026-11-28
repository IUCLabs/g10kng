// Package githubtest is a fake GitHub App API for tests: it verifies the app
// JWT and issues numbered installation tokens.
package githubtest

import (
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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	keyOnce sync.Once
	key     *rsa.PrivateKey
)

// Key is one RSA key shared by every test in the process.
func Key() *rsa.PrivateKey {
	keyOnce.Do(func() {
		var err error
		if key, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
			panic(err)
		}
	})
	return key
}

// KeyFile writes Key as a PKCS#1 PEM file.
func KeyFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(Key())})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type Claims struct {
	Iss string `json:"iss"`
	Iat int64  `json:"iat"`
	Exp int64  `json:"exp"`
}

// VerifyJWT checks an RS256 signature against pub and returns the claims.
func VerifyJWT(jwt string, pub *rsa.PublicKey) (Claims, error) {
	var c Claims
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return c, errors.New("not a JWT")
	}
	enc := base64.RawURLEncoding
	header, err := enc.DecodeString(parts[0])
	if err != nil {
		return c, err
	}
	var h struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(header, &h); err != nil || h.Alg != "RS256" {
		return c, fmt.Errorf("header %s", header)
	}
	sig, err := enc.DecodeString(parts[2])
	if err != nil {
		return c, err
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		return c, err
	}
	payload, err := enc.DecodeString(parts[1])
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal(payload, &c)
}

type Server struct {
	*httptest.Server
	AppID int64
	// Installations maps "owner/repo" to an installation id.
	Installations map[string]int64
	Deny          map[int64]bool
	// Gone installations answer a mint with 404, as after an uninstall.
	Gone  map[int64]bool
	TTL   time.Duration
	Delay time.Duration
	Now   func() time.Time

	mu      sync.Mutex
	lookups int
	mints   map[int64]int
}

func New(t *testing.T) *Server {
	s := &Server{
		AppID:         1234,
		Installations: map[string]int64{},
		Deny:          map[int64]bool{},
		Gone:          map[int64]bool{},
		TTL:           time.Hour,
		Now:           time.Now,
		mints:         map[int64]int{},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// TokenFor is the n-th token minted for an installation.
func TokenFor(install int64, n int) string { return fmt.Sprintf("ghs_fake_%d_%d", install, n) }

func (s *Server) TokenFor(install int64, n int) string { return TokenFor(install, n) }

func (s *Server) Lookups() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookups
}

func (s *Server) Mints(install int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mints[install]
}

func (s *Server) SetDeny(install int64, deny bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Deny[install] = deny
}

func (s *Server) SetGone(install int64, gone bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Gone[install] = gone
}

// Reinstall moves repo to a new installation and retires the old one.
func (s *Server) Reinstall(repo string, id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Gone[s.Installations[repo]] = true
	s.Installations[repo] = id
}

// wantMintBody is the only token request the fake accepts: read-only
// contents, no repository restriction.
const wantMintBody = `{"permissions":{"contents":"read"}}`

func validMintBody(r *http.Request) bool {
	var got, want any
	if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
		return false
	}
	_ = json.Unmarshal([]byte(wantMintBody), &want)
	return reflect.DeepEqual(got, want) && r.Header.Get("Content-Type") == "application/json"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	time.Sleep(s.Delay)
	now := s.Now()
	jwt, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	claims, err := VerifyJWT(jwt, &Key().PublicKey)
	switch {
	case !ok || err != nil:
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "bad JWT"})
		return
	case claims.Iss != strconv.FormatInt(s.AppID, 10):
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "wrong iss"})
		return
	case claims.Iat > now.Unix() || claims.Exp <= now.Unix() || claims.Exp-now.Unix() > 600:
		writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "JWT outside its validity window"})
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if repo, ok := strings.CutPrefix(r.URL.Path, "/repos/"); ok && r.Method == http.MethodGet {
		s.lookups++
		id, found := s.Installations[strings.TrimSuffix(repo, "/installation")]
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]int64{"id": id})
		return
	}
	var install int64
	if _, err := fmt.Sscanf(r.URL.Path, "/app/installations/%d/access_tokens", &install); err != nil || r.Method != http.MethodPost {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	s.mints[install]++
	if !validMintBody(r) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "want body " + wantMintBody})
		return
	}
	if s.Gone[install] {
		writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if s.Deny[install] {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "denied"})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"token":      TokenFor(install, s.mints[install]),
		"expires_at": now.Add(s.TTL).UTC().Format(time.RFC3339),
	})
}
