package app

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/alternayte/fettle/internal/vault"
)

// redactHandler replaces known secret values in every log record (§17 Logs, SI-01).
type redactHandler struct {
	next slog.Handler
	r    *vault.Redactor
}

func (h *redactHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.next.Enabled(ctx, l)
}

func (h *redactHandler) Handle(ctx context.Context, rec slog.Record) error {
	out := slog.NewRecord(rec.Time, rec.Level, h.r.Global(rec.Message), rec.PC)
	rec.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(h.attr(a))
		return true
	})
	return h.next.Handle(ctx, out)
}

func (h *redactHandler) attr(a slog.Attr) slog.Attr {
	switch a.Value.Kind() {
	case slog.KindString:
		return slog.String(a.Key, h.r.Global(a.Value.String()))
	case slog.KindGroup:
		as := a.Value.Group()
		out := make([]any, len(as))
		for i, x := range as {
			out[i] = h.attr(x)
		}
		return slog.Group(a.Key, out...)
	case slog.KindAny:
		if err, ok := a.Value.Any().(error); ok {
			return slog.String(a.Key, h.r.Global(err.Error()))
		}
	}
	return a
}

func (h *redactHandler) WithAttrs(as []slog.Attr) slog.Handler {
	out := make([]slog.Attr, len(as))
	for i, a := range as {
		out[i] = h.attr(a)
	}
	return &redactHandler{next: h.next.WithAttrs(out), r: h.r}
}

func (h *redactHandler) WithGroup(n string) slog.Handler {
	return &redactHandler{next: h.next.WithGroup(n), r: h.r}
}

// NewLogger returns a JSON logger that redacts secrets.
func NewLogger(level string, w io.Writer, r *vault.Redactor) *slog.Logger {
	var l slog.Level
	switch strings.ToLower(level) {
	case "debug":
		l = slog.LevelDebug
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}
	return slog.New(&redactHandler{next: slog.NewJSONHandler(w, &slog.HandlerOptions{Level: l}), r: r})
}

// logRingSize is the number of log records that the server keeps for fettle_get logs.
const logRingSize = 2000

// LogRing keeps the last log records in memory, after redaction. It is an io.Writer for the
// JSON handler, which writes one record in each call.
type LogRing struct {
	mu   sync.Mutex
	recs []string
	next int
	full bool
}

// NewLogRing returns an empty ring.
func NewLogRing() *LogRing { return &LogRing{recs: make([]string, logRingSize)} }

func (r *LogRing) Write(p []byte) (int, error) {
	s := strings.TrimRight(string(p), "\n")
	r.mu.Lock()
	r.recs[r.next] = s
	r.next = (r.next + 1) % len(r.recs)
	if r.next == 0 {
		r.full = true
	}
	r.mu.Unlock()
	return len(p), nil
}

// Last returns up to n records, oldest first, that contain each word of match (case does
// not matter).
func (r *LogRing) Last(n int, match string) []string {
	r.mu.Lock()
	all := make([]string, 0, len(r.recs))
	if r.full {
		all = append(all, r.recs[r.next:]...)
	}
	all = append(all, r.recs[:r.next]...)
	r.mu.Unlock()
	words := strings.Fields(strings.ToLower(match))
	var out []string
	for i := len(all) - 1; i >= 0 && len(out) < n; i-- {
		l := strings.ToLower(all[i])
		ok := true
		for _, w := range words {
			if !strings.Contains(l, w) {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, all[i])
		}
	}
	slices.Reverse(out)
	return out
}
