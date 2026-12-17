package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestCancelReleasesCapacityAndDrainKeepsAnInFlightPost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		canceled := make(chan struct{})
		f := newFixture(t, map[string]string{"MCP_AUTH_TOKENS": "secret-identity:secret-credential"}, map[string]Handler{
			"vector_get_utxos": func(ctx context.Context, raw json.RawMessage) (string, error) {
				started <- struct{}{}
				select {
				case <-ctx.Done():
					close(canceled)
					return "", ctx.Err()
				case <-release:
					return "complete", nil
				}
			},
		})
		f.headers.Set("Authorization", "Bearer secret-credential")
		id := f.initialize()
		service := f.h.(*Service)
		f.send(f.request(http.MethodGet, "/metrics", "", ""), http.StatusNotFound)
		call := func(n string) (context.CancelFunc, chan *httptest.ResponseRecorder) {
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan *httptest.ResponseRecorder, 1)
			req := f.request(http.MethodPost, "/mcp", id, `{"jsonrpc":"2.0","id":`+n+`,"method":"tools/call","params":{"name":"vector_get_utxos","arguments":{"address":"caller-private-address"}}}`).WithContext(ctx)
			go func() { w := httptest.NewRecorder(); service.ServeHTTP(w, req); done <- w }()
			<-started
			return cancel, done
		}
		cancel, first := call("501")
		cancel()
		<-first
		<-canceled
		synctest.Wait()
		stop, second := call("502")
		defer stop()
		check := func(busy string) {
			w := httptest.NewRecorder()
			service.Metrics(w, httptest.NewRequest("GET", "/metrics", nil))
			text := w.Body.String()
			for _, s := range []string{"secret-identity", "secret-credential", "caller-private-address", id} {
				if strings.Contains(text, s) {
					t.Fatal("private request data in metrics")
				}
			}
			for _, s := range []string{`vector_mcp_sessions{state="busy"} ` + busy + "\n", "vector_mcp_in_flight " + busy + "\n", `vector_mcp_calls_total{family="read",outcome="canceled"} 1`} {
				if !strings.Contains(text, s) {
					t.Fatalf("missing measurement: %s", s)
				}
			}
		}
		check("1")
		service.Drain()
		synctest.Wait()
		select {
		case <-second:
			t.Fatal("draining ended an active tool")
		default:
		}
		close(release)
		wantText(t, <-second, "complete", false)
		synctest.Wait()
		check("0")
		f.send(f.request(http.MethodDelete, "/mcp", id, ""), http.StatusOK)
		time.Sleep(time.Minute)
	})
}

// Capture the first flush on the writer's goroutine. Advancing the virtual
// clock does not synchronize reads of the buffer with a later SDK write.
type admissionRecorder struct {
	*httptest.ResponseRecorder
	beforeResult bool
}

func (w *admissionRecorder) Flush() {
	if !w.Flushed {
		w.beforeResult = !strings.Contains(w.Body.String(), "data:")
	}
	w.ResponseRecorder.Flush()
}

func TestQueuedToolStopsOnDisconnectDeadlineOrIdleExpiry(t *testing.T) {
	for _, stop := range [...]string{"disconnect", "deadline", "idle expiry", "tool timeout"} {
		t.Run(stop, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := map[string]string{"VECTOR_RATE_LIMIT_PER_MINUTE": "2"}
				if stop == "idle expiry" {
					env["VECTOR_MCP_SESSION_IDLE_MS"] = "100"
					env["VECTOR_MCP_SESSION_SWEEP_MS"] = "100"
				}
				f := newFixture(t, env, map[string]Handler{
					"vector_await_transaction": func(context.Context, json.RawMessage) (string, error) {
						return "Started.", nil
					},
				})
				sid := f.initialize()
				service := f.h.(*Service)
				if stop == "tool timeout" {
					service.queuePolicy = map[string]QueuePolicy{
						"vector_await_transaction": func(json.RawMessage) (time.Duration, func() string) {
							return time.Second, func() string { return "# Not Confirmed Yet" }
						},
					}
				}
				service.active = make(chan struct{}, 1)
				service.active <- struct{}{} // Keep the worker slot occupied.

				const body = `{"jsonrpc":"2.0","id":501,"method":"tools/call","params":{"name":"vector_await_transaction","arguments":{"txHash":"queued","timeoutSeconds":300}}}`
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				req := f.request(http.MethodPost, "/mcp", sid, body).WithContext(ctx)
				record := httptest.NewRecorder()
				w := &admissionRecorder{ResponseRecorder: record}
				reset := time.Now().Add(time.Minute)
				done := make(chan struct{})
				go func() {
					service.ServeHTTP(w, req)
					close(done)
				}()
				synctest.Wait()
				if !w.beforeResult {
					t.Fatal("queued tool must report admission before any result")
				}
				switch stop {
				case "disconnect":
					cancel()
				case "deadline":
					time.Sleep(330 * time.Second)
				case "tool timeout":
					time.Sleep(time.Second)
				case "idle expiry":
					time.Sleep(201 * time.Millisecond)
				}
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Fatal("the queued POST did not close")
				}
				wantQuota(t, record, "2", "1", reset, "")
				if stop == "deadline" {
					wantText(t, record, "Request canceled.", true)
				} else if stop == "tool timeout" {
					wantText(t, record, "# Not Confirmed Yet", false)
				} else if strings.Contains(record.Body.String(), "Started.") {
					t.Fatal("the queued tool ran after cancellation")
				}
				<-service.active
				if stop == "idle expiry" {
					f.rpc(sid, "ping", "", http.StatusNotFound)
					return
				}
				// Reuse the JSON-RPC ID. Neither the SDK stream nor the old
				// admission may keep a live reference to the canceled POST.
				next := f.send(f.request(http.MethodPost, "/mcp", sid, body), http.StatusOK)
				wantText(t, next, "Started.", false)
				f.send(f.request(http.MethodDelete, "/mcp", sid, ""), http.StatusOK)
			})
		})
	}
}
