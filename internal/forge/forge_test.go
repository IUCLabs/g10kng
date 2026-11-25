package forge

import (
	"archive/tar"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/IUCLabs/g10kng/internal/forge/forgetest"
)

func client(t *testing.T, base string) *Client {
	return &Client{BaseURL: base, CacheDir: filepath.Join(t.TempDir(), "cache")}
}

func TestTarballDownloadsVerifiesAndCaches(t *testing.T) {
	srv := forgetest.New(t)
	data := forgetest.Module(t, "acme-app", "1.2.3", map[string]string{"metadata.json": "{}"})
	srv.Add("acme-app", "1.2.3", data)
	c := client(t, srv.URL+"/")

	p, err := c.Tarball(context.Background(), "acme-app", "1.2.3")
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(p)
	if err != nil || string(got) != string(data) {
		t.Fatalf("cached tarball differs: %v", err)
	}
	if _, err := c.Tarball(context.Background(), "acme-app", "1.2.3"); err != nil {
		t.Fatal(err)
	}
	if n := srv.Hits("/v3/releases/acme-app-1.2.3"); n != 1 {
		t.Errorf("release API hit %d times, want 1 (second call served from cache)", n)
	}
}

func TestTarballChecksumMismatch(t *testing.T) {
	srv := forgetest.New(t)
	srv.Add("acme-app", "1.0.0", forgetest.Module(t, "acme-app", "1.0.0", map[string]string{"a": "b"}))
	srv.CorruptChecksum("acme-app", "1.0.0")
	c := client(t, srv.URL)
	if _, err := c.Tarball(context.Background(), "acme-app", "1.0.0"); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("err = %v", err)
	}
	entries, _ := os.ReadDir(c.CacheDir)
	if len(entries) != 0 {
		t.Errorf("cache kept %d entries after a bad download", len(entries))
	}
}

func TestTarballWithoutChecksumFails(t *testing.T) {
	srv := forgetest.New(t)
	srv.Add("acme-app", "1.0.0", forgetest.Module(t, "acme-app", "1.0.0", map[string]string{"a": "b"}))
	srv.OmitChecksum("acme-app", "1.0.0")
	c := client(t, srv.URL)
	if _, err := c.Tarball(context.Background(), "acme-app", "1.0.0"); err == nil || !strings.Contains(err.Error(), "no file_sha256 or file_md5") {
		t.Fatalf("err = %v", err)
	}
	if n := srv.Hits("/v3/files/acme-app-1.0.0.tar.gz"); n != 0 {
		t.Errorf("downloaded an unverifiable tarball %d times", n)
	}
}

func TestTarballSizeCap(t *testing.T) {
	old := MaxExtractBytes
	MaxExtractBytes = 16
	t.Cleanup(func() { MaxExtractBytes = old })
	srv := forgetest.New(t)
	srv.Add("acme-app", "1.0.0", forgetest.Module(t, "acme-app", "1.0.0", map[string]string{"a": "b"}))
	c := client(t, srv.URL)
	if _, err := c.Tarball(context.Background(), "acme-app", "1.0.0"); err == nil || !strings.Contains(err.Error(), "larger than 16 bytes") {
		t.Fatalf("err = %v", err)
	}
	entries, _ := os.ReadDir(c.CacheDir)
	if len(entries) != 0 {
		t.Errorf("cache kept %d entries after an oversized download", len(entries))
	}
}

func TestInvalidVersionsRejected(t *testing.T) {
	srv := forgetest.New(t)
	srv.Add("acme-app", "1.0.0", nil)
	srv.SetCurrent("acme-app", "../../x")
	c := client(t, srv.URL)
	if _, err := c.Latest(context.Background(), "acme-app"); err == nil || !strings.Contains(err.Error(), "invalid current release") {
		t.Fatalf("Latest err = %v", err)
	}
	if _, err := c.Tarball(context.Background(), "acme-app", "../../x"); err == nil || !strings.Contains(err.Error(), "invalid version") {
		t.Fatalf("Tarball err = %v", err)
	}
	if n := srv.Hits("/v3/releases/acme-app-../../x"); n != 0 {
		t.Errorf("queried the API with an invalid version")
	}
}

func TestSameForge(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"forge.puppetlabs.com", "https://forgeapi.puppet.com", true},
		{"https://forgeapi.puppetlabs.com", "https://forgeapi.puppet.com/", true},
		{"FORGE.puppet.com", "https://forgeapi.puppet.com", true},
		{"https://forge.example.com", "https://u:p@forge.example.com/", true},
		{"forge.example.com", "https://forgeapi.puppet.com", false},
		{"forge.puppetlabs.com", "https://artifacts.example.com/forge", false},
	} {
		if got := SameForge(c.a, c.b); got != c.want {
			t.Errorf("SameForge(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestErrorsOmitBaseURL(t *testing.T) {
	srv := forgetest.New(t)
	_, notFound := client(t, strings.Replace(srv.URL, "http://", "http://user:s3cret@", 1)).Tarball(context.Background(), "acme-missing", "1.0.0")
	if notFound == nil || !strings.Contains(notFound.Error(), "HTTP 404") {
		t.Fatalf("err = %v", notFound)
	}
	_, refused := client(t, "http://user:s3cret@127.0.0.1:1").Latest(context.Background(), "acme-app")
	if refused == nil {
		t.Fatal("expected a connection error")
	}
	for _, err := range []error{notFound, refused} {
		if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "http://") {
			t.Errorf("error leaks the URL: %v", err)
		}
	}
}

func TestLatest(t *testing.T) {
	srv := forgetest.New(t)
	srv.Add("acme-app", "1.0.0", nil)
	srv.Add("acme-app", "2.0.0", nil)
	v, err := client(t, srv.URL).Latest(context.Background(), "acme-app")
	if err != nil || v != "2.0.0" {
		t.Fatalf("Latest = %q, %v", v, err)
	}
}

func TestCacheKey(t *testing.T) {
	if got := CacheKey("https://u:p@forge.example.com/api/?x=1"); got != "forge.example.com/api" {
		t.Errorf("CacheKey = %q", got)
	}
}

func writeTar(t *testing.T, entries ...forgetest.Entry) string {
	p := filepath.Join(t.TempDir(), "r.tar.gz")
	if err := os.WriteFile(p, forgetest.Tarball(t, entries...), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExtract(t *testing.T) {
	tarball := writeTar(t,
		forgetest.Entry{Name: "./", Type: tar.TypeDir},
		forgetest.Entry{Name: "./acme-app-1.0.0/", Type: tar.TypeDir},
		forgetest.Entry{Name: "acme-app-1.0.0/manifests/init.pp", Body: "class app {}\n", Mode: 0o600},
		forgetest.Entry{Name: "acme-app-1.0.0/bin/run", Body: "#!/bin/sh\n", Mode: 0o700},
		forgetest.Entry{Name: "acme-app-1.0.0/manifests/alias.pp", Type: tar.TypeSymlink, Linkname: "init.pp"},
		forgetest.Entry{Name: "acme-app-1.0.0/lib", Type: tar.TypeSymlink, Linkname: "manifests"},
		forgetest.Entry{Name: "acme-app-1.0.0/bin/up", Type: tar.TypeSymlink, Linkname: "../lib/../manifests/./init.pp"},
		forgetest.Entry{Name: "acme-app-1.0.0/README", Type: tar.TypeLink, Linkname: "acme-app-1.0.0/manifests/init.pp"},
	)
	dst := filepath.Join(t.TempDir(), "app")
	if err := Extract(tarball, dst); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "manifests/alias.pp")); err != nil || string(b) != "class app {}\n" {
		t.Errorf("alias.pp = %q, %v", b, err)
	}
	for p, want := range map[string]os.FileMode{"manifests/init.pp": 0o644, "bin/run": 0o755} {
		fi, err := os.Stat(filepath.Join(dst, p))
		if err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s mode = %v, %v; want %v", p, fi.Mode().Perm(), err, want)
		}
	}
	if b, err := os.ReadFile(filepath.Join(dst, "bin/up")); err != nil || string(b) != "class app {}\n" {
		t.Errorf("bin/up = %q, %v", b, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "README")); string(b) != "class app {}\n" {
		t.Errorf("README = %q", b)
	}
}

func TestExtractRejectsUnsafeEntries(t *testing.T) {
	top := forgetest.Entry{Name: "m-1/", Type: tar.TypeDir}
	cases := []struct {
		name    string
		entries []forgetest.Entry
		want    string
	}{
		{"dotdot", []forgetest.Entry{top, {Name: "m-1/../../evil", Body: "x"}}, "escapes the module"},
		{"absolute", []forgetest.Entry{{Name: "/etc/evil", Body: "x"}}, "invalid entry path"},
		{"second top dir", []forgetest.Entry{top, {Name: "other/x", Body: "x"}}, "outside the top-level directory"},
		{"bare file", []forgetest.Entry{{Name: "evil", Body: "x"}}, "not inside a top-level directory"},
		{"symlink absolute", []forgetest.Entry{top, {Name: "m-1/l", Type: tar.TypeSymlink, Linkname: "/etc/passwd"}}, "points outside"},
		{"symlink escape", []forgetest.Entry{top, {Name: "m-1/a/l", Type: tar.TypeSymlink, Linkname: "../../x"}}, "points outside"},
		{"chained symlink escape", []forgetest.Entry{top,
			{Name: "m-1/s1", Type: tar.TypeSymlink, Linkname: "."},
			{Name: "m-1/s2", Type: tar.TypeSymlink, Linkname: "s1/.."}}, "points outside"},
		{"later link redirects earlier", []forgetest.Entry{top,
			{Name: "m-1/s2", Type: tar.TypeSymlink, Linkname: "s1/.."},
			{Name: "m-1/s1", Type: tar.TypeSymlink, Linkname: "."}}, "points outside"},
		{"symlink loop", []forgetest.Entry{top,
			{Name: "m-1/a", Type: tar.TypeSymlink, Linkname: "b"},
			{Name: "m-1/b", Type: tar.TypeSymlink, Linkname: "a"}}, "points outside"},
		{"write through symlink", []forgetest.Entry{top, {Name: "m-1/d", Type: tar.TypeSymlink, Linkname: "."}, {Name: "m-1/d/x", Body: "x"}}, "below a symlink"},
		{"hardlink escape", []forgetest.Entry{top, {Name: "m-1/h", Type: tar.TypeLink, Linkname: "../etc/passwd"}}, "points outside"},
		{"duplicate file", []forgetest.Entry{top, {Name: "m-1/x", Body: "a"}, {Name: "m-1/x", Body: "b"}}, "file exists"},
		{"device", []forgetest.Entry{top, {Name: "m-1/dev", Type: tar.TypeChar}}, "unsupported type"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			dst := filepath.Join(root, "mod")
			err := Extract(writeTar(t, c.entries...), dst)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want containing %q", err, c.want)
			}
			entries, _ := os.ReadDir(root)
			for _, e := range entries {
				if e.Name() != "mod" {
					t.Errorf("wrote %s outside the destination", e.Name())
				}
			}
		})
	}
}

func TestExtractSizeCap(t *testing.T) {
	old := MaxExtractBytes
	MaxExtractBytes = 4
	t.Cleanup(func() { MaxExtractBytes = old })
	err := Extract(writeTar(t, forgetest.Entry{Name: "m-1/x", Body: "too big"}), filepath.Join(t.TempDir(), "m"))
	if err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("err = %v", err)
	}
}
