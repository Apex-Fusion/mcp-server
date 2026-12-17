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

// Koios posts to a route under /api/v1 and decodes its response into dest.
func (c *Client) Koios(ctx context.Context, path string, body, dest any) error {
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
	return c.postJSON(ctx, operation, endpoint.String(), body, dest)
}

func ogmiosOperation(method string) string { return "Ogmios request failed (" + method + ")" }

func rpc[T any](ctx context.Context, c *Client, method string, params any) (T, error) {
	if params == nil {
		params = struct{}{}
	}
	request := struct {
		Version string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
		ID      any    `json:"id"`
	}{Version: "2.0", Method: method, Params: params}
	var response struct {
		Result *T `json:"result"`
		Error  *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	var zero T
	operation := ogmiosOperation(method)
	if err := c.postJSON(ctx, operation, strings.TrimRight(c.OgmiosURL, "/"), request, &response); err != nil {
		return zero, err
	}
	if response.Error != nil {
		return zero, fmt.Errorf("%s: JSON-RPC error %d", operation, response.Error.Code)
	}
	if response.Result == nil {
		return zero, fmt.Errorf("%s: no result", operation)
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

func (c *Client) postJSON(ctx context.Context, operation, endpoint string, body, dest any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return &requestError{operation, "invalid request body", err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return &requestError{operation, "invalid endpoint URL", err}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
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
		return fmt.Errorf("%s: HTTP %d", operation, resp.StatusCode)
	}
	// Bound a reply before decoding it. An on-chain address can have an
	// unbounded number of outputs.
	const maxResponseBytes = 32 << 20
	data, err = io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return &requestError{operation, "could not read response", err}
	}
	if len(data) > maxResponseBytes {
		return fmt.Errorf("%s: response exceeds %d bytes", operation, maxResponseBytes)
	}
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New(operation + ": null response")
	}
	if err := json.Unmarshal(data, dest); err != nil {
		return &requestError{operation, "invalid response", err}
	}
	return nil
}
