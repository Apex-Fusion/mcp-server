package provider

import (
	"context"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type socketTestMessage struct {
	Version string        `json:"jsonrpc"`
	ID      string        `json:"id"`
	Result  int           `json:"result,omitempty"`
	Error   *wireRPCError `json:"error,omitempty"`
}

func socketTestPool(t *testing.T, size int, serve func(int32, *websocket.Conn)) (*socketPool, *atomic.Int32) {
	t.Helper()
	var connections atomic.Int32
	var handlers sync.WaitGroup
	upgrade := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		if r.URL.EscapedPath() != "/ogmios%2Frpc/" || r.URL.RawQuery != "key=fixture" {
			t.Errorf("wrong upgrade target: %s", r.URL.RequestURI())
		}
		ws, err := upgrade.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer ws.Close()
		ws.SetReadDeadline(time.Now().Add(3 * time.Second))
		serve(connections.Add(1), ws)
	}))
	t.Cleanup(func() { server.Close(); handlers.Wait() })
	return socketTestEndpoint(t, server.URL+"/ogmios%2Frpc/?key=fixture", size), &connections
}

func socketTestEndpoint(t *testing.T, url string, size int) *socketPool {
	t.Helper()
	p, err := newSocketPool(url, size)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.close)
	return p
}

func socketTestRequest(t *testing.T, ws *websocket.Conn) socketTestMessage {
	t.Helper()
	var r socketTestMessage
	if err := ws.ReadJSON(&r); err != nil {
		t.Errorf("request: %v", err)
	} else if r.Version != "2.0" || r.ID == "" {
		t.Errorf("invalid request envelope: %+v", r)
	}
	return r
}

func socketTestReply(t *testing.T, ws *websocket.Conn, m socketTestMessage) {
	t.Helper()
	if err := ws.WriteJSON(m); err != nil {
		t.Errorf("reply: %v", err)
	}
}

func socketTestCall(ctx context.Context, p *socketPool, method string) (socketTestMessage, error) {
	var reply socketTestMessage
	err := p.call(ctx, rpcRequest{Version: "2.0", Method: method, Params: struct{}{}}, &reply)
	return reply, err
}

func TestSocketPoolRejectsCrossedReplies(t *testing.T) {
	for _, kind := range []string{"old ID", "wrong version", "RPC refusal"} {
		t.Run(kind, func(t *testing.T) {
			p, connections := socketTestPool(t, 1, func(n int32, ws *websocket.Conn) {
				if n > 1 {
					r := socketTestRequest(t, ws)
					r.Result = 77
					socketTestReply(t, ws, r)
					return
				}
				first := socketTestRequest(t, ws)
				first.Result = 1
				socketTestReply(t, ws, first)
				next := socketTestRequest(t, ws)
				if next.ID == first.ID {
					t.Error("the second request reuses the first request ID")
				}
				next.Result = 19
				switch kind {
				case "old ID":
					next.ID = first.ID
				case "wrong version":
					next.Version = "1.0"
				case "RPC refusal":
					code, message := -32600, "query refused"
					next.Result, next.Error = 0, &wireRPCError{Code: &code, Message: &message}
				}
				socketTestReply(t, ws, next)
				if kind == "RPC refusal" {
					r := socketTestRequest(t, ws)
					r.Result = 77
					socketTestReply(t, ws, r)
				} else if _, _, err := ws.ReadMessage(); err == nil {
					t.Error("the client reuses a socket after an invalid reply")
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if r, err := socketTestCall(ctx, p, utxoMethod); err != nil || r.Result != 1 {
				t.Fatalf("first reply: %+v, %v", r, err)
			}
			reply, err := socketTestCall(ctx, p, utxoMethod)
			wantConnections := int32(2)
			if kind == "RPC refusal" {
				wantConnections = 1
				if err != nil || reply.Error == nil || reply.Error.Code == nil || *reply.Error.Code != -32600 {
					t.Fatalf("RPC refusal: %+v, %v", reply, err)
				}
			} else {
				var reqErr *requestError
				if !errors.As(err, &reqErr) || reqErr.reason != "invalid response" || reply.Result != 0 {
					t.Fatalf("crossed reply: %+v, %v", reply, err)
				}
			}
			if r, err := socketTestCall(ctx, p, utxoMethod); err != nil || r.Result != 77 || connections.Load() != wantConnections {
				t.Fatalf("next reply: %+v, %v; connections %d", r, err, connections.Load())
			}
		})
	}
}

func TestSocketPoolReplaysOnlyStaleReads(t *testing.T) {
	for _, tt := range []struct {
		name, method string
		code         int
		replay       bool
	}{
		{"stale read", utxoMethod, websocket.CloseGoingAway, true},
		{"stale write", "submitTransaction", websocket.CloseGoingAway, false},
		{"policy close", utxoMethod, websocket.ClosePolicyViolation, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, connections := socketTestPool(t, 1, func(n int32, ws *websocket.Conn) {
				r := socketTestRequest(t, ws)
				r.Result = int(n)
				socketTestReply(t, ws, r)
				if n == 1 {
					err := ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(tt.code, "fixture-sensitive-reason"), time.Now().Add(time.Second))
					if err != nil {
						t.Error(err)
					}
					for err == nil {
						_, _, err = ws.ReadMessage()
					}
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if r, err := socketTestCall(ctx, p, utxoMethod); err != nil || r.Result != 1 {
				t.Fatalf("warm reply: %+v, %v", r, err)
			}
			r, err := socketTestCall(ctx, p, tt.method)
			want := int32(1)
			if tt.replay {
				want = 2
				if err != nil || r.Result != 2 {
					t.Fatalf("replayed read: %+v, %v", r, err)
				}
			} else if err == nil || strings.Contains(err.Error(), "fixture-sensitive-reason") {
				t.Fatalf("transport error: %v", err)
			}
			if tt.code == websocket.ClosePolicyViolation {
				var refusal *websocket.CloseError
				if !errors.As(err, &refusal) || refusal.Code != tt.code {
					t.Fatalf("policy close: %v", err)
				}
			}
			if connections.Load() != want {
				t.Fatalf("opened %d connections, want %d", connections.Load(), want)
			}
		})
	}
}

func TestSocketPoolCancellationSeparatesLateReply(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	firstSeen, sendLate, lateSent := make(chan struct{}), make(chan struct{}), make(chan struct{})
	p, connections := socketTestPool(t, 2, func(n int32, ws *websocket.Conn) {
		r := socketTestRequest(t, ws)
		switch n {
		case 1:
			close(firstSeen)
			defer close(lateSent)
			select {
			case <-sendLate:
				r.Result = 11
				ws.WriteJSON(r) // The client has closed this connection.
			case <-ctx.Done():
			}
		case 2:
			close(sendLate)
			<-lateSent
			r.Result = 29
			socketTestReply(t, ws, r)
		default:
			t.Errorf("unexpected connection %d", n)
		}
	})
	first, cancelFirst := context.WithCancel(ctx)
	defer cancelFirst()
	finished := make(chan error, 1)
	go func() {
		_, err := socketTestCall(first, p, utxoMethod)
		finished <- err
	}()
	select {
	case <-firstSeen:
	case <-ctx.Done():
		t.Fatal("the first request did not reach the server")
	}
	waiting, cancelWaiting := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelWaiting()
	if _, err := socketTestCall(waiting, p, utxoMethod); !errors.Is(err, context.DeadlineExceeded) || connections.Load() != 1 {
		t.Fatalf("call did not wait for the first validated reply: %v; connections %d", err, connections.Load())
	}
	cancelFirst()
	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled call: %v", err)
	}
	if r, err := socketTestCall(ctx, p, utxoMethod); err != nil || r.Result != 29 || connections.Load() != 2 {
		t.Fatalf("late reply crossed connections: %+v, %v; connections %d", r, err, connections.Load())
	}
}

func TestSocketPoolBoundsReplyBeforeReadingBody(t *testing.T) {
	p, _ := socketTestPool(t, 1, func(n int32, ws *websocket.Conn) {
		r := socketTestRequest(t, ws)
		if n == 1 {
			header := [10]byte{0x81, 127}
			binary.BigEndian.PutUint64(header[2:], maxReply+1)
			if _, err := ws.NetConn().Write(header[:]); err != nil {
				t.Error(err)
			}
			return
		}
		r.Result = 17
		socketTestReply(t, ws, r)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var large *responseSizeError
	if _, err := socketTestCall(ctx, p, utxoMethod); !errors.As(err, &large) || large.limit != maxReply {
		t.Fatalf("oversize reply: %v", err)
	}
	if r, err := socketTestCall(ctx, p, "queryNetwork/blockHeight"); err != nil || r.Result != 17 {
		t.Fatalf("an oversize UTxO reply stopped a different query: %+v, %v", r, err)
	}
}

func TestSocketPoolDoesNotFollowRedirectOrTrustUnknownCA(t *testing.T) {
	var requests atomic.Int32
	endpoint := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/" {
			t.Error("the upgrade followed a redirect")
		}
		http.Redirect(w, r, "/other", http.StatusFound)
	})
	httpServer := httptest.NewServer(endpoint)
	defer httpServer.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	p := socketTestEndpoint(t, httpServer.URL, 4)
	for _, method := range []string{utxoMethod, "queryNetwork/tip"} {
		var refusal *HTTPStatusError
		if _, err := socketTestCall(ctx, p, method); !errors.As(err, &refusal) || refusal.StatusCode != http.StatusFound || refusal.operation != ogmiosOperation(method) {
			t.Fatalf("redirect refusal: %v", err)
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("redirect or premature redial: %d requests", requests.Load())
	}
	tlsServer := httptest.NewTLSServer(endpoint)
	defer tlsServer.Close()
	var unknown x509.UnknownAuthorityError
	if _, err := socketTestCall(ctx, socketTestEndpoint(t, tlsServer.URL, 1), utxoMethod); !errors.As(err, &unknown) {
		t.Fatalf("untrusted TLS: %v", err)
	}
}

func TestSocketPoolCloseInterruptsUpgrade(t *testing.T) {
	started, disconnected := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(disconnected)
	}))
	t.Cleanup(server.Close)
	p := socketTestEndpoint(t, server.URL, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := socketTestCall(t.Context(), p, utxoMethod)
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("the upgrade did not reach the server")
	}
	p.close()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("pool close: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the pool left the upgrade running")
	}
	select {
	case <-disconnected:
	case <-ctx.Done():
		t.Fatal("the server still sees the closed upgrade")
	}
}
