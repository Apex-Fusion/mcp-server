package server

import (
	"container/list"
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	quotaWindowMS = 60_000
	quotaBuckets  = 4096
	headerLimit   = "X-RateLimit-Limit"
	headerRemain  = "X-RateLimit-Remaining"
	headerReset   = "X-RateLimit-Reset"
	headerRetry   = "Retry-After"
)

type quotaBucket struct {
	identity string
	times    []int64
	first    int
}

type allowance struct {
	limit, remaining int
	expires, waitMS  int64
}

type limiter struct {
	mu      sync.Mutex
	limit   int
	byOwner map[string]*list.Element
	lru     list.List
}

func (l *limiter) check(identity string, w *quotaWriter) allowance {
	l.mu.Lock()
	defer l.mu.Unlock()

	entry := l.byOwner[identity]
	if entry == nil {
		if l.lru.Len() == quotaBuckets {
			oldest := l.lru.Front()
			delete(l.byOwner, oldest.Value.(*quotaBucket).identity)
			l.lru.Remove(oldest)
		}
		entry = l.lru.PushBack(&quotaBucket{identity: identity})
		l.byOwner[identity] = entry
	} else {
		l.lru.MoveToBack(entry)
	}
	b := entry.Value.(*quotaBucket)
	now := time.Now().UnixMilli()
	for b.first < len(b.times) && b.times[b.first] <= now-quotaWindowMS {
		b.first++
	}

	a := allowance{limit: l.limit}
	if len(b.times)-b.first < l.limit {
		if b.first > 0 && len(b.times) == cap(b.times) {
			// Reuse the expired prefix instead of allocating on each rollover.
			b.times = b.times[:copy(b.times, b.times[b.first:])]
			b.first = 0
		}
		b.times = append(b.times, now)
		a.remaining = l.limit - (len(b.times) - b.first)
	} else {
		a.waitMS = b.times[b.first] + quotaWindowMS - now
	}
	a.expires = b.times[b.first] + quotaWindowMS
	if w != nil {
		w.record(a)
	}
	return a
}

// The transport sets SSE headers before dispatch, but writes nothing until
// the first result. Apply the quota snapshot at that first write. The tool
// goroutine never touches the HTTP header map, even if the client disconnects.
type quotaWriter struct {
	http.ResponseWriter
	ctx       context.Context
	mu        sync.Mutex
	quota     allowance
	committed bool
}

func (w *quotaWriter) record(a allowance) {
	w.mu.Lock()
	w.quota = a
	w.mu.Unlock()
}

func (w *quotaWriter) commit() {
	if w.committed {
		return
	}
	w.committed = true
	w.mu.Lock()
	a := w.quota
	w.mu.Unlock()
	if a.limit == 0 {
		return
	}
	h := w.Header()
	h.Set("Access-Control-Expose-Headers", "mcp-session-id, "+headerLimit+", "+headerRemain+", "+headerReset+", "+headerRetry)
	h.Set(headerLimit, strconv.Itoa(a.limit))
	h.Set(headerRemain, strconv.Itoa(a.remaining))
	h.Set(headerReset, strconv.FormatInt((a.expires+999)/1000, 10))
	if a.waitMS > 0 {
		h.Set(headerRetry, strconv.FormatInt((a.waitMS+999)/1000, 10))
	}
}

func (w *quotaWriter) WriteHeader(status int) {
	w.commit()
	w.ResponseWriter.WriteHeader(status)
}

func (w *quotaWriter) Write(p []byte) (int, error) {
	w.commit()
	return w.ResponseWriter.Write(p)
}

func (w *quotaWriter) FlushError() error {
	w.commit()
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *quotaWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
