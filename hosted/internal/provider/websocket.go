package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/gorilla/websocket"
)

const (
	socketCallTimeout = 30 * time.Second
	socketDialTimeout = 5 * time.Second
	socketIdleTimeout = 60 * time.Second
	socketDialBackoff = time.Second
)

var socketRequestID atomic.Uint64
var errSocketBackoff = errors.New("Ogmios WebSocket connection is unavailable")
var errSocketEndpoint = errors.New("invalid Ogmios WebSocket endpoint URL")

type pooledSocket struct {
	wire    *websocket.Conn
	tcp     net.Conn // Abort I/O without waiting for a TLS shutdown.
	expires time.Time
}

type socketPool struct {
	url  string
	size int
	life context.Context
	stop context.CancelFunc

	mu        sync.Mutex
	idle      []*pooledSocket // In expiration order; callers take the newest.
	idleTimer *time.Timer
	changed   chan struct{}
	live      int // Idle, leased and opening sockets.
	opening   bool
	retryAt   time.Time
	status    int
}

func newSocketPool(ogmiosURL string, size int) (*socketPool, error) {
	if size < 1 {
		return nil, errors.New("the Ogmios WebSocket pool size must be positive")
	}
	u, err := url.Parse(ogmiosURL)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.Contains(ogmiosURL, "#") || strings.HasSuffix(u.Host, ":") {
		return nil, errSocketEndpoint
	}
	host := u.Hostname()
	if strings.HasPrefix(u.Host, "[") {
		if addr, err := netip.ParseAddr(host); err != nil || !addr.Is6() {
			return nil, errSocketEndpoint
		}
	} else if strings.Contains(host, ":") {
		return nil, errSocketEndpoint
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errSocketEndpoint
		}
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return nil, errSocketEndpoint
	}
	life, stop := context.WithCancel(context.Background())
	return &socketPool{url: u.String(), size: size, life: life, stop: stop}, nil
}

func (p *socketPool) call(parent context.Context, request rpcRequest, dest any) (failure error) {
	defer observe.Upstream(parent, time.Now())
	defer func() {
		if failure != nil {
			observeRequestFailure(parent, failure)
		}
	}()
	ctx, cancel := context.WithTimeout(parent, socketCallTimeout)
	defer cancel()
	stop := context.AfterFunc(p.life, cancel)
	defer stop()
	operation := ogmiosOperation(request.Method)
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return &requestError{operation, "network error", err}
		}
		id := strconv.FormatUint(socketRequestID.Add(1), 10)
		request.ID = id
		body, err := json.Marshal(request)
		if err != nil {
			return &requestError{operation, "invalid request body", err}
		}
		stale, err := p.exchange(ctx, operation, id, body, dest)
		if !stale || attempt != 0 || !retrySocketRead(request.Method) {
			return err
		}
	}
}

func retrySocketRead(method string) bool {
	switch method {
	case utxoMethod, "queryLedgerState/epoch", "queryLedgerState/protocolParameters", "queryLedgerState/rewardAccountSummaries",
		"queryNetwork/blockHeight", "queryNetwork/startTime", "queryNetwork/tip":
		return true
	}
	return false
}

// A nil socket with no error reserves a slot for a new connection. Do not
// reserve another until Ogmios answers on this one. Upgrade alone does not
// mean that Ogmios has established its connection to the node.
func (p *socketPool) acquire(ctx context.Context, operation string) (*pooledSocket, error) {
	for {
		p.mu.Lock()
		if err := ctx.Err(); err != nil {
			p.mu.Unlock()
			return nil, &requestError{operation, "network error", err}
		}
		if err := p.life.Err(); err != nil {
			p.mu.Unlock()
			return nil, &requestError{operation, "network error", err}
		}
		now := time.Now()
		p.expireLocked(now)
		if n := len(p.idle); n != 0 {
			s := p.idle[n-1]
			p.idle[n-1] = nil
			p.idle = p.idle[:n-1]
			p.mu.Unlock()
			return s, nil
		}
		if !p.opening && p.live < p.size {
			if now.Before(p.retryAt) {
				status := p.status
				p.mu.Unlock()
				if status != 0 {
					return nil, &HTTPStatusError{operation: operation, StatusCode: status}
				}
				return nil, &requestError{operation, "network error", errSocketBackoff}
			}
			p.opening = true
			p.live++
			p.mu.Unlock()
			return nil, nil
		}
		if p.changed == nil {
			p.changed = make(chan struct{})
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, &requestError{operation, "network error", ctx.Err()}
		case <-changed:
		}
	}
}

func (p *socketPool) exchange(ctx context.Context, operation, id string, body []byte, dest any) (stale bool, failure error) {
	s, err := p.acquire(ctx, operation)
	if err != nil {
		return false, err
	}
	opening, answered := s == nil, false
	defer func() {
		var connectErr error
		if opening && !answered && ctx.Err() == nil {
			connectErr = failure
		}
		p.release(s, opening, answered && failure == nil, connectErr)
	}()
	if opening {
		s, err = p.dial(ctx, operation)
		if err != nil {
			return false, err
		}
	}
	answered, err = s.roundTrip(ctx, operation, id, body, dest)
	return !opening && !answered && staleSocket(err), err
}

func (p *socketPool) dial(ctx context.Context, operation string) (*pooledSocket, error) {
	ctx, cancel := context.WithTimeout(ctx, socketDialTimeout)
	defer cancel()
	var tcp net.Conn
	var interrupt func() bool
	dialer := websocket.Dialer{
		Proxy: http.ProxyFromEnvironment,
		NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err == nil {
				tcp = conn
				// Cancellation must also interrupt the HTTP upgrade, after TCP connects.
				interrupt = context.AfterFunc(ctx, func() { conn.Close() })
			}
			return conn, err
		},
	}
	wire, res, err := dialer.DialContext(ctx, p.url, http.Header{"User-Agent": {"vector-mcp-builder"}})
	if interrupt != nil {
		interrupt()
	}
	if err != nil || ctx.Err() != nil {
		if tcp != nil {
			tcp.Close()
		}
		if ctx.Err() != nil {
			return nil, &requestError{operation, "network error", ctx.Err()}
		}
		if res != nil && res.StatusCode != http.StatusSwitchingProtocols {
			return nil, &HTTPStatusError{operation: operation, StatusCode: res.StatusCode}
		}
		return nil, &requestError{operation, "network error", err}
	}
	wire.SetReadLimit(maxReply)
	return &pooledSocket{wire: wire, tcp: tcp}, nil
}

func (s *pooledSocket) roundTrip(ctx context.Context, operation, id string, body []byte, dest any) (answered bool, failure error) {
	stop := context.AfterFunc(ctx, func() { s.tcp.Close() })
	defer func() {
		stop()
		if err := ctx.Err(); err != nil {
			answered, failure = false, &requestError{operation, "network error", err}
		}
	}()
	deadline, _ := ctx.Deadline()
	if err := s.wire.SetReadDeadline(deadline); err != nil {
		return false, &requestError{operation, "network error", err}
	}
	s.wire.SetWriteDeadline(deadline)
	if err := s.wire.WriteMessage(websocket.TextMessage, body); err != nil {
		return false, &requestError{operation, "network error", err}
	}
	kind, reader, err := s.wire.NextReader()
	var data []byte
	if err == nil {
		if kind != websocket.TextMessage {
			return true, &requestError{operation, "invalid response", nil}
		}
		data, err = io.ReadAll(io.LimitReader(reader, maxReply+1))
	}
	if errors.Is(err, websocket.ErrReadLimit) || len(data) > maxReply {
		return true, &responseSizeError{operation: operation, limit: maxReply}
	}
	if err != nil {
		return len(data) != 0, &requestError{operation, "could not read response", &responseReadError{
			cause: err, bytesRead: len(data),
		}}
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return true, &requestError{operation, "null response", nil}
	}
	var header struct {
		Version string `json:"jsonrpc"`
		ID      string `json:"id"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return true, &requestError{operation, "invalid response", err}
	}
	if header.Version != "2.0" || header.ID != id {
		return true, &requestError{operation, "invalid response", nil}
	}
	if err := json.Unmarshal(data, dest); err != nil {
		return true, &requestError{operation, "invalid response", err}
	}
	return true, nil
}

func staleSocket(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var closeErr *websocket.CloseError
	return errors.As(err, &closeErr) &&
		(closeErr.Code == websocket.CloseNormalClosure || closeErr.Code == websocket.CloseGoingAway || closeErr.Code == websocket.CloseAbnormalClosure)
}

func (p *socketPool) release(s *pooledSocket, opening, keep bool, connectErr error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if opening {
		p.opening = false
		if connectErr != nil {
			p.retryAt = time.Now().Add(socketDialBackoff)
			p.status = 0
			if status, ok := connectErr.(*HTTPStatusError); ok {
				p.status = status.StatusCode
			}
		}
	}
	if keep && p.life.Err() == nil {
		s.expires = time.Now().Add(socketIdleTimeout)
		p.idle = append(p.idle, s)
		if p.idleTimer == nil {
			p.idleTimer = time.AfterFunc(socketIdleTimeout, p.expire)
		}
	} else {
		if s != nil {
			s.tcp.Close()
		}
		p.live--
	}
	p.wakeLocked()
}

func (p *socketPool) wakeLocked() {
	if p.changed != nil {
		close(p.changed)
		p.changed = nil
	}
}

func (p *socketPool) expireLocked(now time.Time) {
	n := 0
	for n < len(p.idle) && !now.Before(p.idle[n].expires) {
		p.idle[n].tcp.Close()
		n++
	}
	if n != 0 {
		p.idle = slices.Delete(p.idle, 0, n)
		p.live -= n
		p.wakeLocked()
	}
}

func (p *socketPool) expire() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.life.Err() != nil {
		return
	}
	p.expireLocked(time.Now())
	if len(p.idle) == 0 {
		p.idleTimer = nil
	} else {
		p.idleTimer.Reset(time.Until(p.idle[0].expires))
	}
}

func (p *socketPool) close() {
	p.stop()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.idleTimer != nil {
		p.idleTimer.Stop()
		p.idleTimer = nil
	}
	for _, s := range p.idle {
		s.tcp.Close()
	}
	p.live -= len(p.idle)
	p.idle = nil
	p.wakeLocked()
}
