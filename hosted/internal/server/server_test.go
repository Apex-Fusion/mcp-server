package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/contract"
)

const initParams = `{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"fixture","version":"1"}}`

// Tests drive the HTTP contract, including the status and the SSE data frame.
type fixture struct {
	t       *testing.T
	h       http.Handler
	id      int
	headers http.Header
}

func newFixture(t *testing.T, env map[string]string, handlers map[string]Handler) *fixture {
	t.Helper()
	h, err := New(func(k string) (string, bool) {
		v, present := env[k]
		return v, present
	}, handlers, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{t: t, h: h, headers: make(http.Header)}
}

func (f *fixture) request(method, path, sid, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header = f.headers.Clone()
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
	}
	if method == http.MethodGet {
		r.Header.Set("Accept", "text/event-stream")
	}
	if sid != "" {
		r.Header.Set("Mcp-Session-Id", sid)
		r.Header.Set("Mcp-Protocol-Version", "2025-06-18")
	}
	return r
}

func (f *fixture) send(r *http.Request, wantStatus int) *httptest.ResponseRecorder {
	f.t.Helper()
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != wantStatus {
		f.t.Fatalf("%s %s: status %d, want %d; body %s", r.Method, r.URL.Path, w.Code, wantStatus, w.Body.String())
	}
	return w
}

func (f *fixture) rpc(sid, method, params string, wantStatus int) *httptest.ResponseRecorder {
	f.t.Helper()
	f.id++
	if params != "" {
		params = `,"params":` + params
	}
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q%s}`, f.id, method, params)
	return f.send(f.request(http.MethodPost, "/mcp", sid, body), wantStatus)
}

func (f *fixture) initialize() string {
	f.t.Helper()
	w := f.rpc("", "initialize", initParams, http.StatusOK)
	sid := w.Result().Header.Get("Mcp-Session-Id")
	if sid == "" {
		f.t.Fatalf("initialize did not return a session ID: %s", w.Body.String())
	}
	noQuota(f.t, w)
	f.send(f.request(http.MethodPost, "/mcp", sid, `{"jsonrpc":"2.0","method":"notifications/initialized"}`), http.StatusAccepted)
	return sid
}

func sseData(t *testing.T, w *httptest.ResponseRecorder, out any) {
	t.Helper()
	if got := w.Result().Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("MCP call Content-Type %q, body %s", got, w.Body.String())
	}
	for line := range strings.SplitSeq(w.Body.String(), "\n") {
		if raw, ok := strings.CutPrefix(line, "data: "); ok && raw != "" {
			if err := json.Unmarshal([]byte(raw), out); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("no MCP data frame in %q", w.Body.String())
}

type result struct {
	Result struct {
		Content []struct {
			Type string
			Text string
		}
		IsError bool
	}
	Error json.RawMessage
}

func wantText(t *testing.T, w *httptest.ResponseRecorder, text string, isError bool) {
	t.Helper()
	var response result
	sseData(t, w, &response)
	content := response.Result.Content
	if len(response.Error) != 0 || len(content) != 1 || content[0].Type != "text" || content[0].Text != text || response.Result.IsError != isError {
		t.Fatalf("want MCP text %q with isError=%v, got %s", text, isError, w.Body.String())
	}
}

func noQuota(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	for _, key := range []string{"X-RateLimit-Limit", "X-RateLimit-Remaining", "X-RateLimit-Reset", "Retry-After"} {
		if got := w.Result().Header.Get(key); got != "" {
			t.Fatalf("response has %s: %q without charging a tool call", key, got)
		}
	}
}

func wantQuota(t *testing.T, w *httptest.ResponseRecorder, limit, remaining string, reset time.Time, retry string) {
	t.Helper()
	h := w.Result().Header
	if h.Get("X-RateLimit-Limit") != limit || h.Get("X-RateLimit-Remaining") != remaining ||
		h.Get("X-RateLimit-Reset") != strconv.FormatInt((reset.UnixMilli()+999)/1000, 10) || h.Get("Retry-After") != retry {
		t.Fatalf("wrong quota headers: %v", h)
	}
	if strings.Contains(w.Body.String(), "X-RateLimit") || strings.Contains(w.Body.String(), "Retry-After") {
		t.Fatalf("quota leaked into MCP data: %s", w.Body.String())
	}
}

func TestToolSchemaAndRollingQuota(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const name = "vector_await_transaction"
		f := newFixture(t, map[string]string{"MCP_AUTH_TOKENS": "alice:a,alice:rotated", "VECTOR_RATE_LIMIT_PER_MINUTE": "2"}, map[string]Handler{
			name: func(_ context.Context, args json.RawMessage) (string, error) {
				if bytes.Contains(args, []byte(`"refuse"`)) {
					return "Tool could not complete.", errors.New("low-level failure")
				}
				return string(args), nil
			},
		})
		f.headers.Set("Authorization", "Bearer a")
		sid := f.initialize()
		list := f.rpc(sid, "tools/list", "", http.StatusOK)
		noQuota(t, list)
		var listed struct {
			Result struct {
				Tools []struct {
					Name, Description string
					InputSchema       json.RawMessage
				}
			}
		}
		sseData(t, list, &listed)
		if tools := listed.Result.Tools; len(tools) != 1 || tools[0].Name != name {
			t.Fatalf("tools/list did not restrict inventory to the registered tool: %s", list.Body.String())
		}
		var contractSchemas map[string]struct {
			Description string
			InputSchema json.RawMessage
		}
		if err := json.Unmarshal(contract.ToolSchemas, &contractSchemas); err != nil {
			t.Fatal(err)
		}
		tool := listed.Result.Tools[0]
		want := contractSchemas[name]
		if tool.Description != want.Description || !reflect.DeepEqual(schemaValue(t, tool.InputSchema), schemaValue(t, want.InputSchema)) {
			t.Fatalf("listed schema does not match the contract: %s", tool.InputSchema)
		}

		call := func(sid, args string) *httptest.ResponseRecorder {
			return f.rpc(sid, "tools/call", `{"name":"`+name+`","arguments":`+args+`}`, http.StatusOK)
		}
		invalid := call(sid, `{"txHash":"read","timeoutSeconds":"1.5"}`)
		var response result
		sseData(t, invalid, &response)
		if !response.Result.IsError || len(response.Error) != 0 {
			t.Fatalf("schema violation did not return a tool error: %s", invalid.Body.String())
		}
		noQuota(t, invalid)

		time.Sleep(250 * time.Millisecond)
		first := time.Now()
		// Like the TypeScript input schema, strip undeclared fields before
		// decoding into a handler's case-insensitive Go struct.
		args := `{"txHash":"read","timeoutSeconds":1.5,"TXHASH":"ignored"}`
		admitted := call(sid, args)
		const parsed = `{"timeoutSeconds":1.5,"txHash":"read"}`
		wantText(t, admitted, parsed, false)
		wantQuota(t, admitted, "2", "1", first.Add(time.Minute), "")

		time.Sleep(1501 * time.Millisecond)
		second := time.Now()
		failed := call(sid, `{"txHash":"refuse"}`)
		wantText(t, failed, "Tool could not complete.", true)
		wantQuota(t, failed, "2", "0", first.Add(time.Minute), "")

		// Two bearers with the same label use one identity, even after a new session.
		f.headers.Set("Authorization", "Bearer rotated")
		reconnected := f.initialize()
		for range 2 {
			refused := call(reconnected, args)
			wantText(t, refused, "Rate limit exceeded. Retry after 58499ms.", false)
			wantQuota(t, refused, "2", "0", first.Add(time.Minute), "59")
		}
		time.Sleep(58499 * time.Millisecond)
		recovered := call(reconnected, args)
		wantText(t, recovered, parsed, false)
		wantQuota(t, recovered, "2", "0", second.Add(time.Minute), "")
		f.send(f.request(http.MethodDelete, "/mcp", sid, ""), http.StatusOK)
		f.send(f.request(http.MethodDelete, "/mcp", reconnected, ""), http.StatusOK)
	})
}

func TestConcurrentToolResponseKeepsItsQuotaSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		defer close(release)
		f := newFixture(t, map[string]string{"VECTOR_RATE_LIMIT_PER_MINUTE": "2"}, map[string]Handler{
			"vector_get_utxos": func(_ context.Context, args json.RawMessage) (string, error) {
				if bytes.Contains(args, []byte(`"slow"`)) {
					close(entered)
					<-release
				}
				return "Done.", nil
			},
		})
		sid := f.initialize()
		slow := f.request(http.MethodPost, "/mcp", sid, `{"jsonrpc":"2.0","id":100,"method":"tools/call","params":{"name":"vector_get_utxos","arguments":{"address":"slow"}}}`)
		record := httptest.NewRecorder()
		done := make(chan struct{})
		reset := time.Now().Add(time.Minute)
		go func() {
			f.h.ServeHTTP(record, slow)
			close(done)
		}()
		select {
		case <-entered:
		case <-done:
			t.Fatalf("slow tool did not enter its handler: %s", record.Body.String())
		}
		synctest.Wait()
		if !record.Flushed || strings.Contains(record.Body.String(), "data:") {
			t.Fatal("slow tool did not flush its quota headers before the result")
		}
		wantQuota(t, record, "2", "1", reset, "")
		fast := f.rpc(sid, "tools/call", `{"name":"vector_get_utxos","arguments":{"address":"fast"}}`, http.StatusOK)
		wantQuota(t, fast, "2", "0", reset, "")
		release <- struct{}{}
		<-done
		wantText(t, record, "Done.", false)
		wantQuota(t, record, "2", "1", reset, "")
		f.send(f.request(http.MethodDelete, "/mcp", sid, ""), http.StatusOK)
	})
}

func TestLegacyBatchFlushesQuotaAndRetryBeforeTheFirstEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const params = `{"name":"vector_get_utxos","arguments":{"address":"batch"}}`
		entered, release := make(chan struct{}), make(chan struct{})
		defer close(release)
		f := newFixture(t, map[string]string{"VECTOR_RATE_LIMIT_PER_MINUTE": "1"}, map[string]Handler{
			"vector_get_utxos": func(context.Context, json.RawMessage) (string, error) {
				close(entered)
				<-release
				return "Done.", nil
			},
		})
		const legacy = "2025-03-26"
		init := f.rpc("", "initialize", strings.Replace(initParams, "2025-06-18", legacy, 1), http.StatusOK)
		sid := init.Result().Header.Get(sessionID)
		initialized := f.request(http.MethodPost, "/mcp", sid, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
		initialized.Header.Set(protoVersion, legacy)
		f.send(initialized, http.StatusAccepted)
		duplicate := f.request(http.MethodPost, "/mcp", sid, `[
			{"jsonrpc":"2.0","id":100,"method":"ping"},
			{"jsonrpc":"2.0","id":100,"method":"tools/call","params":`+params+`}
		]`)
		duplicate.Header.Set(protoVersion, legacy)
		noQuota(t, f.send(duplicate, http.StatusBadRequest))
		batch := f.request(http.MethodPost, "/mcp", sid, `[
			{"jsonrpc":"2.0","id":100,"method":"ping"},
			{"jsonrpc":"2.0","id":101,"method":"tools/call","params":{"name":123}},
			{"jsonrpc":"2.0","id":102,"method":"tools/call","params":`+params+`},
			{"jsonrpc":"2.0","id":103,"method":"tools/call","params":`+params+`}
		]`)
		batch.Header.Set(protoVersion, legacy)
		record := httptest.NewRecorder()
		done := make(chan struct{})
		reset := time.Now().Add(time.Minute)
		go func() {
			f.h.ServeHTTP(record, batch)
			close(done)
		}()
		synctest.Wait()
		select {
		case <-entered:
		default:
			t.Fatal("the malformed call consumed the only slot")
		}
		if !record.Flushed || record.Code != http.StatusOK {
			t.Fatal("batch did not flush its headers while the admitted tool was blocked")
		}
		wantQuota(t, record, "1", "0", reset, "60")
		if !strings.Contains(record.Body.String(), `"id":100`) {
			t.Fatal("the ping reply must stream while the tool is blocked")
		}
		release <- struct{}{}
		<-done

		replies := make(map[int]result)
		for line := range strings.SplitSeq(record.Body.String(), "\n") {
			raw, ok := strings.CutPrefix(line, "data: ")
			if !ok || raw == "" {
				continue
			}
			var reply struct {
				ID int
				result
			}
			if err := json.Unmarshal([]byte(raw), &reply); err != nil {
				t.Fatal(err)
			}
			if _, duplicate := replies[reply.ID]; duplicate {
				t.Fatalf("duplicate reply to ID %d: %s", reply.ID, record.Body.String())
			}
			replies[reply.ID] = reply.result
		}
		ping, found := replies[100]
		if len(replies) != 4 || !found || len(ping.Error) != 0 || len(replies[101].Error) == 0 {
			t.Fatalf("missing ping reply or SDK validation error: %s", record.Body.String())
		}
		var doneCount, limitedCount int
		for _, id := range [...]int{102, 103} {
			reply := replies[id]
			if len(reply.Error) != 0 || reply.Result.IsError || len(reply.Result.Content) != 1 {
				t.Fatalf("unexpected tool reply to ID %d: %s", id, record.Body.String())
			}
			switch reply.Result.Content[0].Text {
			case "Done.":
				doneCount++
			case "Rate limit exceeded. Retry after 60000ms.":
				limitedCount++
			}
		}
		if doneCount != 1 || limitedCount != 1 {
			t.Fatalf("want one admitted tool and one quota refusal: %s", record.Body.String())
		}
		f.send(f.request(http.MethodDelete, "/mcp", sid, ""), http.StatusOK)
	})
}

func schemaValue(t *testing.T, raw json.RawMessage) any {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSessionIdentityEvictionAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFixture(t, map[string]string{
			"VECTOR_MCP_MAX_SESSIONS_PER_IDENTITY": "2", "VECTOR_MCP_SESSION_IDLE_MS": "300", "VECTOR_MCP_SESSION_SWEEP_MS": "100",
		}, nil)
		const owner = "198.51.100.10, [::FFFF:203.0.113.2]:7401"
		f.headers.Set("X-Forwarded-For", owner)
		first := f.initialize()
		time.Sleep(20 * time.Millisecond)
		second := f.initialize()
		f.headers.Set("X-Forwarded-For", "spoofed, 203.0.113.2:9002")
		time.Sleep(20 * time.Millisecond)
		f.rpc(first, "tools/list", "", http.StatusOK)

		body := strings.Repeat(" ", 131_073)
		tooLarge := f.request(http.MethodPost, "/mcp", "", body)
		tooLarge.ContentLength = -1 // Force enforcement during the read.
		w := f.send(tooLarge, http.StatusRequestEntityTooLarge)
		want := `{"jsonrpc":"2.0","error":{"code":-32000,"message":"The request body is larger than the limit of 131072 bytes."},"id":null}`
		if w.Body.String() != want {
			t.Fatalf("over-limit refusal body %s", w.Body.String())
		}
		// A rejected upload must not make room by evicting a session.
		f.rpc(second, "tools/list", "", http.StatusOK)
		time.Sleep(20 * time.Millisecond)
		f.rpc(first, "tools/list", "", http.StatusOK)
		third := f.initialize()
		w = f.rpc(second, "tools/list", "", http.StatusNotFound)
		if w.Body.String() != "Session not found" {
			t.Fatalf("unknown session body %q", w.Body.String())
		}
		f.rpc(first, "tools/list", "", http.StatusOK)

		f.headers.Set("X-Forwarded-For", "spoofed, 203.0.113.3")
		w = f.rpc(third, "tools/list", "", http.StatusForbidden)
		if w.Body.String() != "This session belongs to a different identity." {
			t.Fatalf("other identity body %q", w.Body.String())
		}
		other := f.initialize()
		f.send(f.request(http.MethodDelete, "/mcp", other, ""), http.StatusOK)
		f.headers.Set("X-Forwarded-For", owner)
		f.send(f.request(http.MethodDelete, "/mcp", first, ""), http.StatusOK)
		f.rpc(first, "tools/list", "", http.StatusNotFound)

		// An open standalone SSE response still has to expire when the
		// client stops sending requests. Observe its end without a real socket.
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stream := f.request(http.MethodGet, "/mcp", third, "").WithContext(ctx)
		recorder := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			f.h.ServeHTTP(recorder, stream)
			close(done)
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("SSE stream did not stay open")
		default:
		}
		time.Sleep(200 * time.Millisecond)
		f.rpc(third, "ping", "", http.StatusOK)
		time.Sleep(200 * time.Millisecond)
		select {
		case <-done:
			t.Fatal("SSE session expired despite recent activity")
		default:
		}
		time.Sleep(210 * time.Millisecond)
		synctest.Wait()
		select {
		case <-done:
			if recorder.Code != http.StatusOK || recorder.Result().Header.Get("Content-Type") != "text/event-stream" {
				t.Fatalf("SSE open response: %d, %v", recorder.Code, recorder.Result().Header)
			}
		default:
			t.Fatal("idle expiry did not close the SSE stream")
		}
		f.rpc(third, "tools/list", "", http.StatusNotFound)
	})
}

func TestNumericEnvironmentPresence(t *testing.T) {
	if _, err := New(func(string) (string, bool) { return "", false }, nil, nil); err != nil {
		t.Fatalf("unset numeric settings must be accepted: %v", err)
	}
	for _, name := range [...]string{
		"VECTOR_RATE_LIMIT_PER_MINUTE",
		"VECTOR_MCP_MAX_SESSIONS_PER_IDENTITY",
		"VECTOR_MCP_SESSION_IDLE_MS",
		"VECTOR_MCP_SESSION_SWEEP_MS",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(func(key string) (string, bool) { return "", key == name }, nil, nil)
			if err == nil || !strings.HasPrefix(err.Error(), name+" must be an integer") {
				t.Fatalf("explicit empty value must be rejected: %v", err)
			}
		})
	}
}

func TestHTTPGates(t *testing.T) {
	f := newFixture(t, map[string]string{"MCP_AUTH_TOKENS": "team:part:token"}, nil)
	preflight := f.send(f.request(http.MethodOptions, "/mcp", "", ""), http.StatusNoContent)
	health := f.send(f.request(http.MethodGet, "/health", "", ""), http.StatusOK)
	if body := health.Body.String(); body != `{"status":"ok","version":"3.0.0"}` {
		t.Fatalf("health body %q", body)
	}
	missing := f.rpc("absent", "tools/list", "", http.StatusUnauthorized)
	if missing.Result().Header.Get("WWW-Authenticate") != "Bearer" || missing.Body.String() != "Missing Authorization header. Expected: Authorization: Bearer <token>" {
		t.Fatalf("auth must precede lookup: %v %s", missing.Result().Header, missing.Body.String())
	}
	for _, w := range []*httptest.ResponseRecorder{preflight, health, missing} {
		h := w.Result().Header
		if h.Get("Access-Control-Allow-Origin") != "*" || h.Get("Access-Control-Expose-Headers") != "mcp-session-id" {
			t.Fatalf("browser cannot read the response contract: %v", h)
		}
		noQuota(t, w)
	}

	f.headers.Set("Authorization", "bearer part:token")
	f.send(f.request(http.MethodGet, "/sse", "", ""), http.StatusNotFound)
	r := f.request(http.MethodPost, "/mcp", "", "not json")
	r.Header.Del("Accept")
	f.send(r, http.StatusNotAcceptable)
	w := f.send(f.request(http.MethodPost, "/mcp", "", "not json"), http.StatusBadRequest)
	if got := w.Body.String(); got != `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error: Invalid JSON"},"id":null}` {
		t.Fatalf("malformed JSON refusal %q", got)
	}
}
