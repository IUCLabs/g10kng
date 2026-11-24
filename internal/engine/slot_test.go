package engine

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestNextSlotSkipsLeftovers(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"1", "3", "junk", "04"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"7.yaml", ".9.yaml.tmp123", "x.yaml"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	n, err := nextSlot(dir)
	if err != nil || n != 8 {
		t.Errorf("nextSlot = %d, %v; want 8", n, err)
	}
	if n, err := nextSlot(filepath.Join(dir, "missing")); err != nil || n != 1 {
		t.Errorf("empty env nextSlot = %d, %v", n, err)
	}
}

func TestReadCurrent(t *testing.T) {
	root := t.TempDir()
	env := filepath.Join(root, "env")
	if err := os.MkdirAll(filepath.Join(env, "2"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	cases := []struct {
		target string
		want   int
	}{
		{filepath.Join(env, "2"), 2},
		{filepath.Join(env, "5"), 0},
		{filepath.Join(root, "elsewhere", "2"), 0},
		{filepath.Join(env, "2.yaml"), 0},
	}
	for _, c := range cases {
		if err := swapLink(link, c.target); err != nil {
			t.Fatal(err)
		}
		if n, target, err := readCurrent(link, env); err != nil || n != c.want || target != c.target {
			t.Errorf("%s: got %d %q %v, want %d", c.target, n, target, err, c.want)
		}
	}
	if n, _, err := readCurrent(filepath.Join(root, "absent"), env); err != nil || n != 0 {
		t.Errorf("missing link: %d %v", n, err)
	}
}

func TestWriteMetaIsAtomicAndRoundTrips(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	m := &Metadata{Env: "e", Branch: "b", Source: "s", SHA: "abc", Slot: 4, State: StateRetired, CreatedAt: at, RetiredAt: &at}
	if err := writeMeta(dir, m); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "4.yaml" {
		t.Errorf("entries = %v, want only 4.yaml", entries)
	}
	metas, err := loadMetas(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := metas[4]
	if got == nil || got.SHA != "abc" || got.State != StateRetired || !got.RetiredAt.Equal(at) || !got.CreatedAt.Equal(at) {
		t.Errorf("round trip = %+v", got)
	}
}

func TestLockWaitsForHolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	unlock, err := acquireLock(context.Background(), path, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*lockPoll)
	defer cancel()
	if _, err := acquireLock(ctx, path, discardLogger()); err == nil {
		t.Fatal("second lock acquired while held")
	}
	unlock()
	unlock2, err := acquireLock(context.Background(), path, discardLogger())
	if err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	unlock2()
}
