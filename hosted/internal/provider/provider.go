package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
)

// Client reads chain data from Ogmios and Koios.
type Client struct {
	HTTP                *http.Client
	OgmiosURL, KoiosURL string
	ws                  *socketPool
	parameters          *parameterCache
}

// NewClient enables pooled reads and the parameter cache together. Zero keeps
// the HTTP-only transport for providers without WebSocket support.
func NewClient(httpClient *http.Client, ogmiosURL, koiosURL string, poolSize int) (*Client, error) {
	c := &Client{HTTP: httpClient, OgmiosURL: ogmiosURL, KoiosURL: koiosURL}
	if poolSize == 0 {
		return c, nil
	}
	pool, err := newSocketPool(ogmiosURL, poolSize)
	if err != nil {
		return nil, err
	}
	c.ws = pool
	c.parameters = &parameterCache{}
	return c, nil
}

// Close releases the connections after the server has drained its requests.
func (c *Client) Close() {
	if c.ws != nil {
		c.ws.close()
	}
}

// SystemStart returns the genesis system start time in Unix milliseconds.
func (c *Client) SystemStart(ctx context.Context) (int64, error) {
	const method = "queryNetwork/startTime"
	raw, err := rpc[string](ctx, c, method, nil)
	if err != nil {
		return 0, err
	}
	start, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		observe.Fail(ctx)
		return 0, fmt.Errorf("%s: invalid system start time", ogmiosOperation(method))
	}
	return start.UnixMilli(), nil
}

const maxReply = 32 << 20

// KoiosAnswerBytes bounds a page of extended ledger data.
const KoiosAnswerBytes = 16 << 20

// Koios posts to a route under /api/v1 and decodes its response into dest.
func (c *Client) Koios(ctx context.Context, path string, body, dest any) error {
	return c.KoiosLimited(ctx, path, body, dest, maxReply)
}

func (c *Client) KoiosLimited(ctx context.Context, path string, body, dest any, maxBytes int) error {
	return c.koios(ctx, http.MethodPost, path, body, dest, maxBytes)
}

func (c *Client) KoiosGet(ctx context.Context, path string, dest any) error {
	return c.koios(ctx, http.MethodGet, path, nil, dest, KoiosAnswerBytes)
}

func (c *Client) koios(ctx context.Context, method, path string, body, dest any, limit int) error {
	route, query, _ := strings.Cut(strings.TrimLeft(path, "/"), "?")
	operation := "Koios " + route
	endpoint, err := url.Parse(c.KoiosURL)
	if err != nil || endpoint.Host == "" {
		if c.KoiosURL != "" {
			observe.Fail(ctx)
		}
		return fmt.Errorf("%s: invalid endpoint URL", operation)
	}
	if !strings.HasSuffix(strings.TrimRight(endpoint.Path, "/"), "/api/v1") {
		endpoint = endpoint.JoinPath("api", "v1")
	}
	endpoint = endpoint.JoinPath(route)
	if query != "" {
		if endpoint.RawQuery != "" {
			endpoint.RawQuery += "&"
		}
		endpoint.RawQuery += query
	}
	return c.requestJSON(ctx, method, operation, endpoint.String(), body, dest, limit)
}

func ogmiosOperation(method string) string { return "Ogmios request failed (" + method + ")" }

type rpcRequest struct {
	Version string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
	ID      any    `json:"id"`
}

var ErrNoRPCResult = errors.New("the node gave no list")

func rpc[T any](ctx context.Context, c *Client, method string, params any) (T, error) {
	if params == nil {
		params = struct{}{}
	}
	request := rpcRequest{Version: "2.0", Method: method, Params: params}
	var response struct {
		Result *T            `json:"result"`
		Error  *wireRPCError `json:"error"`
	}
	var zero T
	operation := ogmiosOperation(method)
	list := method == utxoMethod || method == "evaluateTransaction"
	var err error
	if c.ws != nil && (strings.HasPrefix(method, "queryLedgerState/") || strings.HasPrefix(method, "queryNetwork/")) {
		err = c.ws.call(ctx, request, &response)
	} else {
		err = c.requestJSON(ctx, http.MethodPost, operation, strings.TrimRight(c.OgmiosURL, "/"), request, &response, maxReply)
	}
	if err != nil {
		var shape *json.UnmarshalTypeError
		if list && errors.As(err, &shape) && shape.Field == "result" {
			return zero, fmt.Errorf("%s: %w", operation, ErrNoRPCResult)
		}
		return zero, err
	}
	if response.Error != nil {
		err := c.nodeError(method, "", response.Error)
		observeRequestFailure(ctx, err)
		return zero, err
	}
	if response.Result == nil {
		observe.Fail(ctx)
		if list {
			return zero, fmt.Errorf("%s: %w", operation, ErrNoRPCResult)
		}
		return zero, fmt.Errorf("%s: invalid response", operation)
	}
	if raw, ok := any(response.Result).(*json.RawMessage); ok && list && (*raw)[0] != '[' {
		observe.Fail(ctx)
		return zero, fmt.Errorf("%s: %w", operation, ErrNoRPCResult)
	}
	return *response.Result, nil
}

// requestError keeps the underlying error available to errors.Is and errors.As
// without returning transport URLs or service response content to callers.
type requestError struct {
	operation, reason string
	cause             error
}

func (e *requestError) Error() string { return e.operation + ": " + e.reason }
func (e *requestError) Unwrap() error { return e.cause }

// HTTPStatusError is an upstream HTTP failure, not a JSON-RPC verdict.
type HTTPStatusError struct {
	operation  string
	StatusCode int
}

func statusLabel(code int) string {
	return strings.TrimSpace(fmt.Sprintf("%d %s", code, http.StatusText(code)))
}

func (e *HTTPStatusError) Error() string { return e.operation + ": " + statusLabel(e.StatusCode) }

type responseSizeError struct {
	operation string
	limit     int
}

func (e *responseSizeError) Error() string {
	return fmt.Sprintf("%s: response exceeds %d bytes", e.operation, e.limit)
}

type responseReadError struct {
	cause       error
	bytesRead   int
	koiosCapped bool
}

func (e *responseReadError) Error() string { return e.cause.Error() }
func (e *responseReadError) Unwrap() error { return e.cause }

func observeRequestFailure(ctx context.Context, err error) {
	if node, ok := err.(*RPCError); ok && node.Method == "evaluateTransaction" && node.Code >= 3000 && node.Code < 4000 {
		// Ogmios answered with a transaction evaluation verdict.
		observe.Refuse(ctx)
		return
	}
	observe.Fail(ctx)
}

func exceedsDeclaredSize(resp *http.Response, limit int) bool {
	if resp.ContentLength > int64(limit) {
		return true
	}
	declared := resp.Header.Get("Content-Length")
	if declared == "" {
		return false
	}
	n, _ := strconv.ParseInt(declared, 10, 64)
	return n > int64(limit)
}

func (c *Client) requestJSON(ctx context.Context, method, operation, endpoint string, body, dest any, maxResponseBytes int) (failure error) {
	defer observe.Upstream(ctx, time.Now())
	defer func() {
		if failure != nil {
			observeRequestFailure(ctx, failure)
		}
	}()
	var source io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return &requestError{operation, "invalid request body", err}
		}
		source = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, source)
	if err != nil {
		return &requestError{operation, "invalid endpoint URL", err}
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", "vector-mcp-builder")
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return &requestError{operation, "network error", err}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if call, ok := body.(rpcRequest); ok && !exceedsDeclaredSize(resp, 1<<20) {
			var failed struct {
				Error *wireRPCError `json:"error"`
			}
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if err == nil && json.Unmarshal(raw, &failed) == nil && failed.Error != nil &&
				failed.Error.Code != nil && failed.Error.Message != nil {
				return c.nodeError(call.Method, statusLabel(resp.StatusCode), failed.Error)
			}
		}
		return &HTTPStatusError{operation: operation, StatusCode: resp.StatusCode}
	}
	// Bound a reply before decoding it. An on-chain address can have an
	// unbounded number of outputs.
	if exceedsDeclaredSize(resp, maxResponseBytes) {
		return &responseSizeError{operation: operation, limit: maxResponseBytes}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxResponseBytes)+1))
	if len(data) > maxResponseBytes {
		return &responseSizeError{operation: operation, limit: maxResponseBytes}
	}
	if err != nil {
		return &requestError{operation, "could not read response", &responseReadError{
			cause: err, bytesRead: len(data), koiosCapped: maxResponseBytes != maxReply,
		}}
	}
	if _, raw := dest.(*json.RawMessage); !raw && bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return &requestError{operation, "null response", nil}
	}
	if err := json.Unmarshal(data, dest); err != nil {
		return &requestError{operation, "invalid response", err}
	}
	return nil
}
