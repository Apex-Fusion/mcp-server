package cosign

import (
	"container/list"
	"sync"
	"time"
)

const (
	callerOriginLimit = 3
	originLimit       = 30
	maxCallerOrigins  = 10_000
	maxOrigins        = 1_000
	quotaWindowMS     = 60_000
)

type callerOrigin struct{ caller, origin string }

type bucket[K comparable] struct {
	key   K
	times []int64
	first int
}

type windows[K comparable] struct {
	entries  map[K]*list.Element
	lru      list.List
	capacity int
}

func (w *windows[K]) touch(key K, at int64) *bucket[K] {
	elem := w.entries[key]
	if elem == nil {
		if w.entries == nil {
			w.entries = make(map[K]*list.Element)
		}
		if w.lru.Len() == w.capacity {
			oldest := w.lru.Front()
			delete(w.entries, oldest.Value.(*bucket[K]).key)
			w.lru.Remove(oldest)
		}
		b := &bucket[K]{key: key}
		w.entries[key] = w.lru.PushBack(b)
		return b
	}
	w.lru.MoveToBack(elem)
	b := elem.Value.(*bucket[K])
	for b.first < len(b.times) && at-b.times[b.first] >= quotaWindowMS {
		b.first++
	}
	return b
}

func (b *bucket[K]) wait(at int64, limit int) int64 {
	if len(b.times)-b.first < limit {
		return 0
	}
	return b.times[b.first] + quotaWindowMS - at
}

func (b *bucket[K]) count(at int64) {
	if b.first > 0 && len(b.times) == cap(b.times) {
		b.times = b.times[:copy(b.times, b.times[b.first:])]
		b.first = 0
	}
	b.times = append(b.times, at)
}

type originLimiter struct {
	mu       sync.Mutex
	byCaller windows[callerOrigin]
	byOrigin windows[string]
}

func newOriginLimiter() *originLimiter {
	return &originLimiter{
		byCaller: windows[callerOrigin]{capacity: maxCallerOrigins},
		byOrigin: windows[string]{capacity: maxOrigins},
	}
}

var sharedLimiter = newOriginLimiter()

// Reserve both quotas or neither. Refresh recency even on a refusal, and
// prefer the caller limit when both quotas are full.
func (l *originLimiter) check(origin, caller string, now func() time.Time) (waitMS int64, callerLimited bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	at := now().UnixMilli()
	pair := l.byCaller.touch(callerOrigin{caller, origin}, at)
	host := l.byOrigin.touch(origin, at)
	if wait := pair.wait(at, callerOriginLimit); wait > 0 {
		return wait, true
	}
	if wait := host.wait(at, originLimit); wait > 0 {
		return wait, false
	}
	pair.count(at)
	host.count(at)
	return 0, false
}
