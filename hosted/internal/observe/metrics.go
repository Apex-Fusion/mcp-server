// Package observe records fixed-cardinality counters only. No caller-provided
// strings, endpoint names or response bodies are written to logs or labels.
package observe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

var families = [...]string{"read", "build", "marketplace", "submit", "wait", "cosign"}
var outcomes = [...]string{"ok", "refusal", "invalid", "rate_limited", "error", "canceled", "busy"}

const (
	OK = iota
	Refusal
	Invalid
	Limited
	Failure
	Canceled
	Busy
)

var bounds = [...]time.Duration{5 * time.Millisecond, 10 * time.Millisecond, 25 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 5 * time.Second, 15 * time.Second, 60 * time.Second, 300 * time.Second}

type histogram struct {
	buckets [len(bounds) + 1]atomic.Uint64
	nanos   atomic.Int64
}

func (h *histogram) add(d time.Duration) {
	i := 0
	for i < len(bounds) && d > bounds[i] {
		i++
	}
	h.buckets[i].Add(1)
	h.nanos.Add(int64(d))
}
func (h *histogram) write(w io.Writer, name, labels string) {
	var n uint64
	for i, bound := range bounds {
		n += h.buckets[i].Load()
		fmt.Fprintf(w, "%s_bucket{%s,le=\"%g\"} %d\n", name, labels, bound.Seconds(), n)
	}
	n += h.buckets[len(bounds)].Load()
	fmt.Fprintf(w, "%s_bucket{%s,le=\"+Inf\"} %d\n%s_count{%s} %d\n%s_sum{%s} %g\n", name, labels, n, name, labels, n, name, labels, float64(h.nanos.Load())/1e9)
}

type family struct {
	calls              [len(outcomes)]atomic.Uint64
	duration, upstream histogram
}
type Stats struct {
	started              int64
	values               [len(families)]family
	Active, Queued       atomic.Int64
	Overload, AuthErrors atomic.Uint64
}

func New() *Stats { return &Stats{started: time.Now().Unix()} }
func familyOf(name string) int {
	switch {
	case strings.HasPrefix(name, "vector_build_"):
		return 1
	case strings.HasPrefix(name, "vector_marketplace_"):
		return 2
	case name == "vector_submit_transaction":
		return 3
	case name == "vector_await_transaction":
		return 4
	case name == "vector_delegation_request_cosign":
		return 5
	}
	return 0
}

type callKey struct{}
type Call struct {
	stats *Stats
	index int
	start time.Time
	wait  atomic.Int64
	// Providers know when an operation failed before the tool converts
	// its error to an ordinary MCP text response.
	outcome atomic.Int32
}

func (s *Stats) Begin(ctx context.Context, name string) (context.Context, *Call) {
	return s.BeginAt(ctx, name, time.Now())
}

func (s *Stats) BeginAt(ctx context.Context, name string, start time.Time) (context.Context, *Call) {
	c := &Call{stats: s, index: familyOf(name), start: start}
	return context.WithValue(ctx, callKey{}, c), c
}

// Entered includes time spent in the admission queue.
func Entered(ctx context.Context) time.Time {
	if c, ok := ctx.Value(callKey{}).(*Call); ok {
		return c.start
	}
	return time.Now()
}

// WaitElapsed ends a normal confirmation wait, even during a provider read.
var WaitElapsed = errors.New("confirmation wait elapsed")

func Fail(ctx context.Context) {
	if context.Cause(ctx) == WaitElapsed {
		return
	}
	if c, ok := ctx.Value(callKey{}).(*Call); ok {
		c.outcome.Store(Failure)
	}
}

func Refuse(ctx context.Context) {
	if c, ok := ctx.Value(callKey{}).(*Call); ok {
		c.outcome.CompareAndSwap(OK, Refusal)
	}
}

// Upstream measures a complete provider operation. Time in concurrent calls
// is cumulative, not a quantity to subtract from the elapsed time.
func Upstream(ctx context.Context, start time.Time) {
	if c, ok := ctx.Value(callKey{}).(*Call); ok {
		d := time.Since(start)
		c.wait.Add(int64(d))
		c.stats.values[c.index].upstream.add(d)
	}
}
func (c *Call) Finish(outcome int) {
	if result := int(c.outcome.Load()); result != OK && (outcome == OK || outcome == Refusal) {
		outcome = result
	}
	d := time.Since(c.start)
	f := &c.stats.values[c.index]
	f.calls[outcome].Add(1)
	f.duration.add(d)
	if outcome == Failure || outcome == Busy || d >= 2*time.Second {
		slog.Warn("tool completed", "family", families[c.index], "outcome", outcomes[outcome], "elapsed_ms", d.Milliseconds(), "upstream_ms", time.Duration(c.wait.Load()).Milliseconds())
	}
}
func (s *Stats) Write(w io.Writer, busy, idle int) {
	fmt.Fprintf(w, "# TYPE process_start_time_seconds gauge\nprocess_start_time_seconds %d\n", s.started)
	var usage syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &usage) == nil {
		fmt.Fprintf(w, "# TYPE process_cpu_seconds_total counter\nprocess_cpu_seconds_total %g\n# TYPE vector_mcp_peak_resident_bytes gauge\nvector_mcp_peak_resident_bytes %d\n", float64(usage.Utime.Nano()+usage.Stime.Nano())/1e9, usage.Maxrss*1024)
	}
	if bytes, err := os.ReadFile("/proc/self/statm"); err == nil {
		var pages, resident uint64
		if n, _ := fmt.Sscan(string(bytes), &pages, &resident); n == 2 {
			fmt.Fprintf(w, "# TYPE process_resident_memory_bytes gauge\nprocess_resident_memory_bytes %d\n", resident*uint64(os.Getpagesize()))
		}
	}
	fmt.Fprintf(w, "# TYPE go_goroutines gauge\ngo_goroutines %d\n# TYPE vector_mcp_sessions gauge\nvector_mcp_sessions{state=\"busy\"} %d\nvector_mcp_sessions{state=\"idle\"} %d\n", runtime.NumGoroutine(), busy, idle)
	fmt.Fprintf(w, "# TYPE vector_mcp_in_flight gauge\nvector_mcp_in_flight %d\n# TYPE vector_mcp_queued gauge\nvector_mcp_queued %d\n# TYPE vector_mcp_overload_total counter\nvector_mcp_overload_total %d\n# TYPE vector_mcp_auth_failures_total counter\nvector_mcp_auth_failures_total %d\n", s.Active.Load(), s.Queued.Load(), s.Overload.Load(), s.AuthErrors.Load())
	fmt.Fprintln(w, "# TYPE vector_mcp_calls_total counter\n# TYPE vector_mcp_call_seconds histogram\n# TYPE vector_mcp_upstream_seconds histogram")
	for i, name := range families {
		f := &s.values[i]
		labels := `family="` + name + `"`
		for j, outcome := range outcomes {
			fmt.Fprintf(w, "vector_mcp_calls_total{%s,outcome=%q} %d\n", labels, outcome, f.calls[j].Load())
		}
		f.duration.write(w, "vector_mcp_call_seconds", labels)
		f.upstream.write(w, "vector_mcp_upstream_seconds", labels)
	}
}
