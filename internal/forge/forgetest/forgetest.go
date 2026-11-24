// Package forgetest serves an in-memory Forge v3 API for tests.
package forgetest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type Entry struct {
	Name     string
	Body     string
	Type     byte
	Linkname string
	Mode     int64
}

// Tarball builds a gzipped tar of entries; Type defaults to a regular file.
func Tarball(t testing.TB, entries ...Entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.Name, Typeflag: e.Type, Linkname: e.Linkname, Mode: e.Mode}
		if hdr.Typeflag == 0 {
			hdr.Typeflag = tar.TypeReg
		}
		if hdr.Mode == 0 {
			hdr.Mode = 0o644
			if hdr.Typeflag == tar.TypeDir {
				hdr.Mode = 0o755
			}
		}
		if hdr.Typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.Body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.Body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Module builds a release tarball wrapped in the usual top-level directory.
func Module(t testing.TB, slug, version string, files map[string]string) []byte {
	t.Helper()
	top := slug + "-" + version
	entries := []Entry{{Name: top + "/", Type: tar.TypeDir}}
	for name, body := range files {
		entries = append(entries, Entry{Name: top + "/" + name, Body: body})
	}
	return Tarball(t, entries...)
}

type Server struct {
	*httptest.Server
	mu       sync.Mutex
	releases map[string][]byte
	latest   map[string]string
	badSum   map[string]bool
	noSum    map[string]bool
	current  map[string]string
	hits     map[string]int
}

func New(t testing.TB) *Server {
	s := &Server{releases: map[string][]byte{}, latest: map[string]string{}, badSum: map[string]bool{}, noSum: map[string]bool{}, current: map[string]string{}, hits: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// Add publishes a release and makes it the module's latest.
func (s *Server) Add(slug, version string, tarball []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releases[slug+"-"+version] = tarball
	s.latest[slug] = version
}

// CorruptChecksum makes the API advertise a wrong sha256 for a release.
func (s *Server) CorruptChecksum(slug, version string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.badSum[slug+"-"+version] = true
}

// OmitChecksum makes the API advertise no digest for a release.
func (s *Server) OmitChecksum(slug, version string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noSum[slug+"-"+version] = true
}

// SetCurrent overrides the version the module API reports as current.
func (s *Server) SetCurrent(slug, version string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current[slug] = version
}

// Hits counts requests to path.
func (s *Server) Hits(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hits[r.URL.Path]++
	switch {
	case strings.HasPrefix(r.URL.Path, "/v3/modules/"):
		slug := strings.TrimPrefix(r.URL.Path, "/v3/modules/")
		v, ok := s.latest[slug]
		if cur, set := s.current[slug]; set {
			v, ok = cur, true
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"current_release": map[string]string{"version": v}})
	case strings.HasPrefix(r.URL.Path, "/v3/releases/"):
		name := strings.TrimPrefix(r.URL.Path, "/v3/releases/")
		data, ok := s.releases[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		sum := sha256.Sum256(data)
		digest := hex.EncodeToString(sum[:])
		if s.badSum[name] {
			digest = strings.Repeat("0", 64)
		}
		rel := map[string]string{"file_uri": "/v3/files/" + name + ".tar.gz", "file_sha256": digest}
		if s.noSum[name] {
			delete(rel, "file_sha256")
		}
		_ = json.NewEncoder(w).Encode(rel)
	case strings.HasPrefix(r.URL.Path, "/v3/files/"):
		data, ok := s.releases[strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v3/files/"), ".tar.gz")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	default:
		http.NotFound(w, r)
	}
}
