// Package forge downloads module releases from a Puppet Forge v3 API and
// unpacks them safely.
package forge

import (
	"context"
	"crypto/md5" //nolint:gosec // only used when the Forge offers no sha256
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/IUCLabs/g10kng/internal/puppetfile"
)

const maxJSON = 4 << 20

// Client talks to one Forge. Errors never include BaseURL, which may carry
// credentials.
type Client struct {
	BaseURL  string
	HTTP     *http.Client
	CacheDir string
}

type release struct {
	FileURI    string `json:"file_uri"`
	FileSHA256 string `json:"file_sha256"`
	FileMD5    string `json:"file_md5"`
}

// Latest returns the current release version of author-name.
func (c *Client) Latest(ctx context.Context, slug string) (string, error) {
	var mod struct {
		CurrentRelease struct {
			Version string `json:"version"`
		} `json:"current_release"`
	}
	if err := c.getJSON(ctx, "/v3/modules/"+url.PathEscape(slug), &mod); err != nil {
		return "", fmt.Errorf("forge: module %s: %w", slug, err)
	}
	v := mod.CurrentRelease.Version
	if v == "" {
		return "", fmt.Errorf("forge: module %s has no current release", slug)
	}
	if !puppetfile.ValidVersion(v) {
		return "", fmt.Errorf("forge: module %s has invalid current release %q", slug, v)
	}
	return v, nil
}

// Tarball returns the path of the cached release tarball, downloading and
// verifying it first when it is not cached yet.
func (c *Client) Tarball(ctx context.Context, slug, version string) (string, error) {
	if !puppetfile.ValidVersion(version) {
		return "", fmt.Errorf("forge: module %s: invalid version %q", slug, version)
	}
	dst := filepath.Join(c.CacheDir, slug+"-"+version+".tar.gz")
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}
	name := slug + "-" + version
	var rel release
	if err := c.getJSON(ctx, "/v3/releases/"+url.PathEscape(name), &rel); err != nil {
		return "", fmt.Errorf("forge: release %s: %w", name, err)
	}
	if rel.FileURI == "" {
		return "", fmt.Errorf("forge: release %s has no file_uri", name)
	}
	if err := c.download(ctx, rel, dst); err != nil {
		return "", fmt.Errorf("forge: download %s: %w", name, err)
	}
	return dst, nil
}

func (c *Client) download(ctx context.Context, rel release, dst string) error {
	var (
		h    hash.Hash
		want string
	)
	switch {
	case rel.FileSHA256 != "":
		h, want = sha256.New(), rel.FileSHA256
	case rel.FileMD5 != "":
		h, want = md5.New(), rel.FileMD5 //nolint:gosec // integrity check against the Forge's own digest
	default:
		return errors.New("release advertises no file_sha256 or file_md5")
	}
	resp, err := c.get(ctx, rel.FileURI)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := os.MkdirAll(c.CacheDir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(c.CacheDir, ".download-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, MaxExtractBytes+1))
	if err != nil {
		_ = tmp.Close()
		return redact(err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if n > MaxExtractBytes {
		return fmt.Errorf("release tarball is larger than %d bytes", MaxExtractBytes)
	}
	if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, want) {
		return fmt.Errorf("checksum mismatch: got %s, want %s", got, want)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

func (c *Client) getJSON(ctx context.Context, path string, v any) error {
	resp, err := c.get(ctx, path)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSON)).Decode(v); err != nil {
		return fmt.Errorf("decode response: %w", redact(err))
	}
	return nil
}

// get fetches ref, a path below BaseURL or an absolute URL from the API.
func (c *Client) get(ctx context.Context, ref string) (*http.Response, error) {
	target := strings.TrimRight(c.BaseURL, "/") + ref
	if u, err := url.Parse(ref); err == nil && u.IsAbs() {
		target = ref
	} else if !strings.HasPrefix(ref, "/") {
		return nil, errors.New("unexpected relative file_uri")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, errors.New("invalid forge URL")
	}
	req.Header.Set("User-Agent", "g10kng")
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, redact(err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp, nil
}

// redact drops the URL from net/http errors.
func redact(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

var forgeAliases = map[string]string{
	"forge.puppetlabs.com":    "forgeapi.puppet.com",
	"forgeapi.puppetlabs.com": "forgeapi.puppet.com",
	"forge.puppet.com":        "forgeapi.puppet.com",
}

// SameForge reports whether two Forge references, bare hosts or URLs, name
// the same Forge. The historic Puppet Forge hostnames count as one.
func SameForge(a, b string) bool {
	return forgeHost(a) == forgeHost(b)
}

func forgeHost(ref string) string {
	if !strings.Contains(ref, "://") {
		ref = "https://" + ref
	}
	u, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	host := strings.ToLower(u.Hostname())
	if canon, ok := forgeAliases[host]; ok {
		return canon
	}
	return host
}

// CacheKey names a per-Forge cache directory without any credentials in
// baseURL.
func CacheKey(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "invalid"
	}
	u.User = nil
	u.RawQuery, u.Fragment = "", ""
	return u.Host + strings.TrimRight(u.Path, "/")
}
