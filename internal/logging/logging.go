// Package logging builds the g10kng slog logger.
package logging

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
)

// OutputKey names a string attr holding captured command output. The text
// format writes it as indented lines after the record instead of inline.
const OutputKey = "output"

const outputPrefix = "  | "

type Format string

const (
	Text Format = "text"
	JSON Format = "json"
)

func ParseFormat(s string) (Format, error) {
	switch f := Format(s); f {
	case Text, JSON:
		return f, nil
	}
	return "", fmt.Errorf("unknown log format %q (want text or json)", s)
}

func New(w io.Writer, format Format, level slog.Leveler) *slog.Logger {
	opts := &slog.HandlerOptions{Level: level}
	if format == JSON {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	s := &blockWriter{w: w}
	return slog.New(&blockHandler{w: s, inner: slog.NewTextHandler(s, opts)})
}

// blockWriter appends the pending output block to the record line so both
// reach w in one write and concurrent records never interleave with it.
type blockWriter struct {
	mu    sync.Mutex
	w     io.Writer
	block []byte
}

func (b *blockWriter) Write(p []byte) (int, error) {
	if len(b.block) == 0 {
		return b.w.Write(p)
	}
	buf := make([]byte, 0, len(p)+len(b.block))
	buf = append(append(buf, p...), b.block...)
	if _, err := b.w.Write(buf); err != nil {
		return 0, err
	}
	return len(p), nil
}

type blockHandler struct {
	w     *blockWriter
	inner slog.Handler
}

func (h *blockHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h *blockHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &blockHandler{w: h.w, inner: h.inner.WithAttrs(attrs)}
}

func (h *blockHandler) WithGroup(name string) slog.Handler {
	return &blockHandler{w: h.w, inner: h.inner.WithGroup(name)}
}

func (h *blockHandler) Handle(ctx context.Context, r slog.Record) error {
	var block []byte
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == OutputKey && a.Value.Kind() == slog.KindString {
			block = indent(a.Value.String())
			return true
		}
		out.AddAttrs(a)
		return true
	})
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	h.w.block = block
	defer func() { h.w.block = nil }()
	return h.inner.Handle(ctx, out)
}

func indent(s string) []byte {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return nil
	}
	var b bytes.Buffer
	for line := range strings.SplitSeq(s, "\n") {
		b.WriteString(outputPrefix)
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.Bytes()
}
