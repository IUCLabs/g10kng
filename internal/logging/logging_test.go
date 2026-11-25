package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

func noTime(s string) string {
	var out []string
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if strings.HasPrefix(l, "time=") {
			_, l, _ = strings.Cut(l, " ")
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

func TestTextWritesOutputAsIndentedBlock(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, Text, slog.LevelInfo).With("run", 1)
	log.Error("hook failed", "env", "broken", OutputKey, "first\n  second \"q\"\n\n", "err", "exit status 1")
	log.Info("next")
	want := "level=ERROR msg=\"hook failed\" run=1 env=broken err=\"exit status 1\"\n" +
		"  | first\n" +
		"  |   second \"q\"\n" +
		"level=INFO msg=next run=1"
	if got := noTime(buf.String()); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestTextEmptyOutputWritesNoBlock(t *testing.T) {
	var buf bytes.Buffer
	New(&buf, Text, slog.LevelInfo).Error("hook failed", OutputKey, "")
	if got := noTime(buf.String()); got != `level=ERROR msg="hook failed"` {
		t.Errorf("got %q", got)
	}
}

func TestJSONKeepsOutputField(t *testing.T) {
	var buf bytes.Buffer
	New(&buf, JSON, slog.LevelInfo).Error("hook failed", OutputKey, "a\nb\n")
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatal(err)
	}
	if rec["output"] != "a\nb\n" || rec["msg"] != "hook failed" {
		t.Errorf("record = %v", rec)
	}
}

func TestLevelFilters(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, Text, slog.LevelWarn)
	log.Info("hidden")
	log.Warn("shown", OutputKey, "x")
	if got := noTime(buf.String()); got != "level=WARN msg=shown\n  | x" {
		t.Errorf("got %q", got)
	}
}

func TestConcurrentBlocksStayWithTheirRecord(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, Text, slog.LevelInfo)
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			id := string(rune('a' + i%26))
			log.Error("f", "id", id, OutputKey, id+"1\n"+id+"2\n")
		})
	}
	wg.Wait()
	lines := strings.Split(noTime(buf.String()), "\n")
	if len(lines) != 150 {
		t.Fatalf("%d lines", len(lines))
	}
	for i := 0; i < len(lines); i += 3 {
		id := strings.TrimPrefix(lines[i], "level=ERROR msg=f id=")
		if lines[i+1] != "  | "+id+"1" || lines[i+2] != "  | "+id+"2" {
			t.Fatalf("block split from its record at %d:\n%s", i, strings.Join(lines[i:i+3], "\n"))
		}
	}
}

func TestParseFormat(t *testing.T) {
	for _, s := range []string{"text", "json"} {
		if f, err := ParseFormat(s); err != nil || string(f) != s {
			t.Errorf("%s: %v %v", s, f, err)
		}
	}
	if _, err := ParseFormat("yaml"); err == nil {
		t.Error("yaml accepted")
	}
}
