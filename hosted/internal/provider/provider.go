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
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
)

// Client reads chain data from Ogmios and Koios.
type Client struct {
	HTTP                *http.Client
	OgmiosURL, KoiosURL string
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
		return 0, fmt.Errorf("%s: invalid system start time", ogmiosOperation(method))
	}
	return start.UnixMilli(), nil
}

const maxReply = 32 << 20

// Koios posts to a route under /api/v1 and decodes its response into dest.
func (c *Client) Koios(ctx context.Context, path string, body, dest any) error {
	return c.KoiosLimited(ctx, path, body, dest, maxReply)
}

func (c *Client) KoiosLimited(ctx context.Context, path string, body, dest any, maxBytes int) error {
	return c.koios(ctx, http.MethodPost, path, body, dest, maxBytes)
}

func (c *Client) KoiosGet(ctx context.Context, path string, dest any) error {
	return c.koios(ctx, http.MethodGet, path, nil, dest, maxReply)
}

func (c *Client) koios(ctx context.Context, method, path string, body, dest any, limit int) error {
	route, query, _ := strings.Cut(strings.TrimLeft(path, "/"), "?")
	operation := "Koios " + route
	endpoint, err := url.Parse(c.KoiosURL)
	if err != nil || endpoint.Host == "" {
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
	if err := c.requestJSON(ctx, http.MethodPost, operation, strings.TrimRight(c.OgmiosURL, "/"), request, &response, maxReply); err != nil {
		var shape *json.UnmarshalTypeError
		if list && errors.As(err, &shape) && shape.Field == "result" {
			return zero, fmt.Errorf("%s: %w", operation, ErrNoRPCResult)
		}
		return zero, err
	}
	if response.Error != nil {
		return zero, c.nodeError(method, "", response.Error)
	}
	if response.Result == nil {
		if list {
			return zero, fmt.Errorf("%s: %w", operation, ErrNoRPCResult)
		}
		return zero, fmt.Errorf("%s: invalid response", operation)
	}
	if raw, ok := any(response.Result).(*json.RawMessage); ok && list && (*raw)[0] != '[' {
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

func (c *Client) requestJSON(ctx context.Context, method, operation, endpoint string, body, dest any, maxResponseBytes int) error {
	defer observe.Upstream(ctx, time.Now())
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
		status := strings.TrimSpace(fmt.Sprintf("%d %s", resp.StatusCode, http.StatusText(resp.StatusCode)))
		if call, ok := body.(rpcRequest); ok {
			var failed struct {
				Error *wireRPCError `json:"error"`
			}
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if err == nil && json.Unmarshal(raw, &failed) == nil && failed.Error != nil {
				return c.nodeError(call.Method, status, failed.Error)
			}
		}
		return fmt.Errorf("%s: %s", operation, status)
	}
	// Bound a reply before decoding it. An on-chain address can have an
	// unbounded number of outputs.
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxResponseBytes)+1))
	if err != nil {
		return &requestError{operation, "could not read response", err}
	}
	if len(data) > maxResponseBytes {
		return fmt.Errorf("%s: response exceeds %d bytes", operation, maxResponseBytes)
	}
	if _, raw := dest.(*json.RawMessage); !raw && bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New(operation + ": null response")
	}
	if err := json.Unmarshal(data, dest); err != nil {
		return &requestError{operation, "invalid response", err}
	}
	return nil
}
