package server

import (
	"container/list"
	"context"
	"crypto/rand"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type sessionKey struct{}

// Identity is the authenticated quota key, not a name supplied in tool arguments.
func Identity(ctx context.Context) string {
	if s, ok := ctx.Value(sessionKey{}).(*session); ok {
		return s.identity
	}
	return ""
}

// Capture the SDK connection so eviction closes its streams immediately. A
// graceful ServerSession.Close waits on in-flight tools before closing them.
type sessionTransport struct {
	mcp.StreamableServerTransport
	conn     *quotaConn
	requests *sync.Map
}

func (t *sessionTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, err := t.StreamableServerTransport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	t.conn = &quotaConn{Connection: conn, requests: t.requests}
	return t.conn, nil
}

type session struct {
	identity  string
	transport sessionTransport
	sdk       *mcp.ServerSession
	busy      atomic.Int64

	// Guarded by the registry mutex.
	elem     *list.Element
	lastSeen time.Time
}

func (s *session) close() {
	_ = s.transport.conn.Close()
}

type sessions struct {
	mu       sync.Mutex
	byID     map[string]*session
	byOwner  map[string]*list.List
	cap      int
	idle     time.Duration
	interval time.Duration
	timer    *time.Timer
}

func (ss *sessions) lookup(id, identity string) (*session, bool) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	s := ss.byID[id]
	if s == nil {
		return nil, false
	}
	if s.identity != identity {
		return nil, true
	}
	s.lastSeen = time.Now()
	ss.byOwner[identity].MoveToBack(s.elem)
	return s, false
}

func (ss *sessions) atCapLocked(identity string) *session {
	if owner := ss.byOwner[identity]; owner != nil && owner.Len() >= ss.cap {
		return owner.Front().Value.(*session)
	}
	return nil
}

func (ss *sessions) evictAtCap(identity string) {
	ss.mu.Lock()
	evicted := ss.atCapLocked(identity)
	if evicted != nil {
		ss.removeLocked(evicted)
	}
	ss.mu.Unlock()
	if evicted != nil {
		evicted.close()
	}
}

func (ss *sessions) open(server *mcp.Server, identity string, requests *sync.Map) (*session, error) {
	s := &session{identity: identity, transport: sessionTransport{requests: requests}}
	s.transport.SessionID = rand.Text()
	var err error
	s.sdk, err = server.Connect(context.WithValue(context.Background(), sessionKey{}, s), &s.transport, nil)
	if err != nil {
		return nil, err
	}

	ss.mu.Lock()
	// Check again under the insertion lock. Another initialize can finish
	// while this request connects its transport.
	evicted := ss.atCapLocked(identity)
	if evicted != nil {
		ss.removeLocked(evicted)
	}
	owner := ss.byOwner[identity]
	if owner == nil {
		owner = list.New()
		ss.byOwner[identity] = owner
	}
	s.elem = owner.PushBack(s)
	s.lastSeen = time.Now()
	ss.byID[s.transport.SessionID] = s
	if ss.timer == nil {
		ss.timer = time.AfterFunc(ss.interval, ss.sweep)
	}
	ss.mu.Unlock()
	if evicted != nil {
		evicted.close()
	}
	return s, nil
}

func (ss *sessions) removeLocked(s *session) {
	delete(ss.byID, s.transport.SessionID)
	owner := ss.byOwner[s.identity]
	owner.Remove(s.elem)
	if owner.Len() == 0 {
		delete(ss.byOwner, s.identity)
	}
	s.elem = nil
}

func (ss *sessions) remove(s *session) {
	ss.mu.Lock()
	if s.elem != nil {
		ss.removeLocked(s)
	}
	ss.mu.Unlock()
	s.close()
}

func (ss *sessions) sweep() {
	ss.mu.Lock()
	cutoff := time.Now().Add(-ss.idle)
	var expired []*session
	for _, s := range ss.byID {
		if s.lastSeen.Before(cutoff) {
			ss.removeLocked(s)
			expired = append(expired, s)
		}
	}
	if len(ss.byID) == 0 {
		ss.timer = nil
	} else {
		ss.timer.Reset(ss.interval)
	}
	ss.mu.Unlock()
	for _, s := range expired {
		s.close()
	}
}
