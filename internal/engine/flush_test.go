package engine

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/IUCLabs/g10kng/internal/config"
)

type flushServer struct {
	*httptest.Server
	status int
	mu     sync.Mutex
	calls  []string
}

func (s *flushServer) got() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]string(nil), s.calls...)
	sort.Strings(out)
	s.calls = nil
	return out
}

// newFlushServer starts a TLS server that requires a client certificate
// signed by a CA it generates, and returns flush config pointing at it.
func newFlushServer(t *testing.T, status int) (*flushServer, config.PuppetserverFlush) {
	t.Helper()
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "g10kng-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		IsCA:         true, BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	clientCert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	writePEM := func(name, typ string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b}), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	s := &flushServer{status: status}
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cn := ""
		if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
			cn = r.TLS.PeerCertificates[0].Subject.CommonName
		}
		s.mu.Lock()
		s.calls = append(s.calls, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery+" "+cn)
		s.mu.Unlock()
		w.WriteHeader(s.status)
	}))
	pool := x509.NewCertPool()
	pool.AddCert(clientCert)
	s.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool, MinVersion: tls.VersionTLS12}
	s.StartTLS()
	t.Cleanup(s.Close)

	return s, config.PuppetserverFlush{
		Enabled: true,
		URL:     s.URL + "/",
		Cert:    writePEM("client.pem", "CERTIFICATE", der),
		Key:     writePEM("client.key", "PRIVATE KEY", keyDER),
		CA:      writePEM("ca.pem", "CERTIFICATE", s.Certificate().Raw),
	}
}

func flushCall(env string) string {
	return "DELETE /puppet-admin-api/v1/environment-cache?environment=" + env + " g10kng-client"
}

func TestFlushAfterSwapAndRemoval(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	srv, fc := newFlushServer(t, http.StatusNoContent)
	f.cfg.G10kng.PuppetserverFlush = fc
	e := f.engine()

	f.mustDeploy(e)
	if got, want := srv.got(), []string{flushCall("benvin_foo_bar"), flushCall("main")}; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("flushes = %q, want %q", got, want)
	}
	f.mustDeploy(e)
	if got := srv.got(); len(got) != 0 {
		t.Errorf("unchanged deploy flushed %q", got)
	}
	gitT(t, r.dir, "branch", "-D", "benvin/foo-bar")
	f.mustDeploy(e)
	if got, want := srv.got(), []string{flushCall("benvin_foo_bar")}; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("flushes after removal = %q, want %q", got, want)
	}
}

func TestFlushFailureDoesNotFailDeploy(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	srv, fc := newFlushServer(t, http.StatusInternalServerError)
	f.cfg.G10kng.PuppetserverFlush = fc
	var logs bytes.Buffer
	res := f.mustDeploy(f.engine(WithLogger(slog.New(slog.NewTextHandler(&logs, nil)))))
	if res["main"].Action != ActionDeployed || f.target("main") != f.slot("main", 1) {
		t.Errorf("result = %+v", res["main"])
	}
	if got := srv.got(); len(got) != 1 {
		t.Errorf("flushes = %q", got)
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "500 Internal Server Error") {
		t.Errorf("no warning logged:\n%s", logs.String())
	}

	f.cfg.G10kng.PuppetserverFlush.Key = filepath.Join(t.TempDir(), "missing.key")
	r.commit(map[string]string{"data/common.yaml": "---\nkey: two\n"})
	logs.Reset()
	if res := f.mustDeploy(f.engine(WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))); res["main"].Action != ActionDeployed {
		t.Errorf("result = %+v", res["main"])
	}
	if !strings.Contains(logs.String(), "load client cert") {
		t.Errorf("no warning for unreadable key:\n%s", logs.String())
	}
}

func TestUnreachablePuppetserverSkipsRemainingFlushes(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	f.cfg.G10kng.Workers = 1
	_, fc := newFlushServer(t, http.StatusNoContent)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fc.URL = "https://" + ln.Addr().String()
	_ = ln.Close()
	f.cfg.G10kng.PuppetserverFlush = fc
	var logs bytes.Buffer
	res := f.mustDeploy(f.engine(WithLogger(slog.New(slog.NewTextHandler(&logs, nil)))))
	for _, env := range []string{"main", "benvin_foo_bar"} {
		if res[env].Action != ActionDeployed {
			t.Errorf("%s = %+v", env, res[env])
		}
	}
	out := logs.String()
	if n := strings.Count(out, "puppetserver environment cache flush failed"); n != 1 {
		t.Errorf("%d flush attempts logged, want 1:\n%s", n, out)
	}
	if !strings.Contains(out, "skipped remaining environment cache flushes") || !strings.Contains(out, "skipped=1") {
		t.Errorf("no skip warning:\n%s", out)
	}
}

func TestFlushAfterAllSwaps(t *testing.T) {
	r := newBranchedRemote(t)
	f := newFixture(t, r)
	f.cfg.G10kng.Workers = 1
	srv, fc := newFlushServer(t, http.StatusNoContent)
	f.cfg.G10kng.PuppetserverFlush = fc
	e := f.engine()
	e.beforeSwap = func(string, int) error {
		if got := srv.got(); len(got) != 0 {
			t.Errorf("flushed %q before every swap was done", got)
		}
		return nil
	}
	f.mustDeploy(e)
	if got := srv.got(); len(got) != 2 {
		t.Errorf("flushes = %q", got)
	}
}

func TestIsUnreachable(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&url.Error{Op: "Delete", Err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}}, true},
		{&url.Error{Op: "Delete", Err: context.DeadlineExceeded}, true},
		{errors.New("500 Internal Server Error"), false},
		{&net.OpError{Op: "read", Err: syscall.ECONNRESET}, false},
	} {
		if got := isUnreachable(tc.err); got != tc.want {
			t.Errorf("isUnreachable(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestFlushDisabledByDefault(t *testing.T) {
	r := newRemote(t, baseFiles)
	f := newFixture(t, r)
	if f.cfg.G10kng.PuppetserverFlush.Enabled {
		t.Fatal("flush enabled by default")
	}
	srv, fc := newFlushServer(t, http.StatusNoContent)
	fc.Enabled = false
	f.cfg.G10kng.PuppetserverFlush = fc
	f.mustDeploy(f.engine())
	if got := srv.got(); len(got) != 0 {
		t.Errorf("disabled flush called %q", got)
	}
}
