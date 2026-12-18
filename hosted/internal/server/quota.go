package server

import (
	"container/list"
	"context"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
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

func (l *limiter) check(ctx context.Context, identity string, post *postQuota) (allowance, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ctx.Err() != nil || post.ctx.Err() != nil {
		return allowance{}, false
	}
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
	// Record checks in limiter order, but do not flush under the limiter lock.
	post.record(a)
	return a, true
}

type postCall struct {
	post *postQuota
	tool bool
}

// quotaConn observes the SDK's dispatch and replies. The SDK still owns
// request validation, cancellation, stream association and SSE framing.
type quotaConn struct {
	mcp.Connection
	requests *sync.Map // HTTP request key -> *postQuota
	calls    sync.Map  // JSON-RPC ID -> postCall, for tool-bearing POSTs only
}

func (c *quotaConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() {
		if extra, ok := req.Extra.(*mcp.RequestExtra); ok {
			if key := extra.Header.Get(requestKey); key != "" {
				if v, ok := c.requests.Load(key); ok {
					post := v.(*postQuota)
					if post.ready != nil {
						post.track(req)
					}
				}
			}
		}
	}
	return msg, err
}

func (c *quotaConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	if resp, ok := msg.(*jsonrpc.Response); ok {
		if v, ok := c.calls.LoadAndDelete(resp.ID); ok {
			call := v.(postCall)
			if resp.Error != nil && call.post.deferError(ctx, resp, call.tool) {
				return nil
			}
			<-call.post.ready
		}
	}
	return c.Connection.Write(ctx, msg)
}

type pendingReply struct {
	ctx  context.Context
	resp *jsonrpc.Response
}

// postQuota holds the HTTP response until every tool in the POST has either
// checked quota or been refused before the check. It does not wait for tools
// to finish. Successful SDK replies are asynchronous and can wait for ready.
// Errors can come from synchronous SDK dispatch, so defer their delivery
// without blocking dispatch of the rest of the batch.
type postQuota struct {
	ctx   context.Context
	conn  *quotaConn
	ready chan struct{} // A single call has no other reply that can overtake it.

	mu      sync.Mutex
	w       http.ResponseWriter // nil after ServeHTTP returns
	pending int
	rate    allowance
	retryMS int64
	ids     []jsonrpc.ID
	early   []pendingReply
}

func (p *postQuota) track(req *jsonrpc.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.w != nil {
		p.conn.calls.Store(req.ID, postCall{post: p, tool: req.Method == "tools/call"})
		p.ids = append(p.ids, req.ID)
	}
}

func (p *postQuota) record(a allowance) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rate = a
	if a.waitMS > 0 {
		p.retryMS = a.waitMS
	}
}

func (p *postQuota) finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.finishLocked()
}

func (p *postQuota) deferError(ctx context.Context, resp *jsonrpc.Response, tool bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if tool {
		// Typed tool handlers always return an MCP tool result, even on a
		// refusal. A JSON-RPC error did not reach tool admission.
		p.finishLocked()
	}
	if p.w == nil || p.pending == 0 {
		return false
	}
	p.early = append(p.early, pendingReply{ctx, resp})
	return true
}

func (p *postQuota) finishLocked() {
	if p.w == nil {
		return
	}
	p.pending--
	if p.pending != 0 {
		return
	}
	if p.ready != nil {
		defer close(p.ready)
	}
	if p.ctx.Err() == nil && p.rate.limit != 0 {
		h := p.w.Header() // The SDK sets the SSE headers before dispatch.
		h.Set("Access-Control-Expose-Headers", "mcp-session-id, "+headerLimit+", "+headerRemain+", "+headerReset+", "+headerRetry)
		h.Set(headerLimit, strconv.Itoa(p.rate.limit))
		h.Set(headerRemain, strconv.Itoa(p.rate.remaining))
		h.Set(headerReset, strconv.FormatInt((p.rate.expires+999)/1000, 10))
		if p.retryMS > 0 {
			h.Set(headerRetry, strconv.FormatInt((p.retryMS+999)/1000, 10))
		}
		// A comment also sends a data frame through proxies that buffer a
		// header-only HTTP/2 flush. It is not an MCP event.
		_, _ = io.WriteString(p.w, ": ok\n\n")
		_ = http.NewResponseController(p.w).Flush()
	}
	p.send(p.early)
	p.early = nil
}

func (p *postQuota) close() {
	p.mu.Lock()
	p.w = nil
	if p.ready != nil && p.pending != 0 {
		close(p.ready)
	}
	for _, id := range p.ids {
		if v, ok := p.conn.calls.Load(id); ok && v.(postCall).post == p {
			p.conn.calls.CompareAndDelete(id, v)
		}
	}
	early := p.early
	p.early = nil
	p.mu.Unlock()
	// The SDK has released its writer. Send deferred replies to the SDK
	// nonetheless so it drops its in-flight request IDs on disconnect.
	p.send(early)
}

func (p *postQuota) send(replies []pendingReply) {
	for _, reply := range replies {
		_ = p.conn.Connection.Write(reply.ctx, reply.resp)
	}
}
