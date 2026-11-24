package forge

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// MaxExtractBytes caps the unpacked size of one release.
var MaxExtractBytes int64 = 2 << 30

// Extract unpacks a release tarball into dst, dropping the single top-level
// directory every Forge release is wrapped in. Entries that would land or
// point outside dst, device files and writes through symlinks are rejected.
func Extract(tarball, dst string) error {
	f, err := os.Open(tarball)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(tarball), err)
	}
	if err := extract(tar.NewReader(gz), dst); err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(tarball), err)
	}
	return nil
}

func extract(tr *tar.Reader, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	top := ""
	budget := MaxExtractBytes
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader || (hdr.Typeflag == tar.TypeDir && path.Clean(hdr.Name) == ".") {
			continue
		}
		first, rel, err := splitEntry(hdr.Name)
		if err != nil {
			return err
		}
		if top == "" {
			top = first
		} else if first != top {
			return fmt.Errorf("entry %q is outside the top-level directory %q", hdr.Name, top)
		}
		if rel == "" {
			if hdr.Typeflag != tar.TypeDir {
				return fmt.Errorf("entry %q is not inside a top-level directory", hdr.Name)
			}
			continue
		}
		if err := checkParents(dst, rel); err != nil {
			return err
		}
		target := filepath.Join(dst, filepath.FromSlash(rel))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			if fi, err := os.Lstat(target); err != nil || !fi.IsDir() {
				return fmt.Errorf("entry %q: not a directory", hdr.Name)
			}
		case tar.TypeReg:
			budget -= hdr.Size
			if budget < 0 {
				return fmt.Errorf("release unpacks to more than %d bytes", MaxExtractBytes)
			}
			if err := writeFile(tr, target, hdr.FileInfo().Mode()); err != nil {
				return fmt.Errorf("entry %q: %w", hdr.Name, err)
			}
		case tar.TypeSymlink:
			if path.IsAbs(hdr.Linkname) || escapes(path.Join(path.Dir(rel), hdr.Linkname)) {
				return fmt.Errorf("symlink %q points outside the module: %q", hdr.Name, hdr.Linkname)
			}
			if err := mkParent(target); err != nil {
				return err
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			lfirst, lrel, err := splitEntry(hdr.Linkname)
			if err != nil || lfirst != top || lrel == "" {
				return fmt.Errorf("hardlink %q points outside the module: %q", hdr.Name, hdr.Linkname)
			}
			if err := checkParents(dst, lrel); err != nil {
				return err
			}
			src := filepath.Join(dst, filepath.FromSlash(lrel))
			if fi, err := os.Lstat(src); err != nil || !fi.Mode().IsRegular() {
				return fmt.Errorf("hardlink %q: target %q is not an extracted file", hdr.Name, hdr.Linkname)
			}
			if err := mkParent(target); err != nil {
				return err
			}
			if err := os.Link(src, target); err != nil {
				return err
			}
		default:
			return fmt.Errorf("entry %q has unsupported type %q", hdr.Name, hdr.Typeflag)
		}
	}
}

// splitEntry validates an archive path and splits off its first component.
func splitEntry(name string) (string, string, error) {
	if name == "" || path.IsAbs(name) || strings.Contains(name, `\`) {
		return "", "", fmt.Errorf("invalid entry path %q", name)
	}
	for _, part := range strings.Split(name, "/") {
		if part == ".." {
			return "", "", fmt.Errorf("entry path %q escapes the module", name)
		}
	}
	clean := path.Clean(name)
	if clean == "." {
		return "", "", fmt.Errorf("invalid entry path %q", name)
	}
	first, rest, _ := strings.Cut(clean, "/")
	return first, rest, nil
}

func escapes(p string) bool {
	c := path.Clean(p)
	return c == ".." || strings.HasPrefix(c, "../")
}

// checkParents refuses a path whose existing ancestors below root include a
// symlink, so no write can follow a link the archive created earlier.
func checkParents(root, rel string) error {
	dir := root
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		dir = filepath.Join(dir, part)
		fi, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("entry %q is below a symlink", rel)
		}
	}
	return nil
}

func mkParent(p string) error { return os.MkdirAll(filepath.Dir(p), 0o755) }

func writeFile(r io.Reader, target string, mode fs.FileMode) error {
	if err := mkParent(target); err != nil {
		return err
	}
	perm := fs.FileMode(0o644)
	if mode&0o111 != 0 {
		perm = 0o755
	}
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, r); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
