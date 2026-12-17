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
