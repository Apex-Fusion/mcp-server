package provider

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
)

const submitResponseLimit = 64 << 10
const submitOperation = "Submit API request failed (submitTx)"

var errSubmitHash = errors.New("Transaction was submitted but the response could not be parsed as a transaction hash. The transaction may or may not have been accepted - check the explorer before retrying.")

func submitURL() string {
	if configured := os.Getenv("VECTOR_SUBMIT_URL"); configured != "" {
		return strings.TrimRight(configured, "/")
	}
	return "https://submit.vector.testnet.apexfusion.org/api/submit/tx"
}

// Submit sends the signed bytes to the configured submit API. It never
// follows a redirect or supplies a replayable request body.
func (c *Client) Submit(ctx context.Context, signed []byte) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, submitURL(), bytes.NewReader(signed))
	if err != nil {
		return "", &requestError{submitOperation, "network error", err}
	}
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/cbor")
	req.Header.Set("User-Agent", "vector-mcp-builder")
	client := http.DefaultClient
	if c.HTTP != nil {
		client = c.HTTP
	}
	once := *client
	once.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	defer observe.Upstream(ctx, time.Now())
	res, err := once.Do(req)
	if err != nil {
		return "", &requestError{submitOperation, "network error", err}
	}
	defer res.Body.Close()
	status := res.StatusCode
	if status >= 300 && status < 400 {
		return "", fmt.Errorf("%s: %d %s", submitOperation, status, http.StatusText(status))
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, submitResponseLimit+1))
	if status < 200 || status >= 300 {
		detail := "response could not be read"
		switch {
		case err != nil:
		case len(body) > submitResponseLimit:
			detail = "response exceeds the size limit"
		default:
			detail = c.Scrub(string(body))
		}
		label := strings.TrimSpace(fmt.Sprintf("%d %s", status, http.StatusText(status)))
		return "", fmt.Errorf("Transaction submission rejected (%s): %s", label, detail)
	}
	if err != nil || len(body) > submitResponseLimit {
		return "", errSubmitHash
	}
	return parseSubmitHash(body)
}

func parseSubmitHash(body []byte) (string, error) {
	body = bytes.TrimSpace(body)
	var text string
	if len(body) != 0 {
		switch body[0] {
		case '"':
			if json.Unmarshal(body, &text) == nil && submitHashValid(text) {
				return text, nil
			}
		case '{':
			var fields map[string]json.RawMessage
			if json.Unmarshal(body, &fields) == nil {
				for _, field := range [...]string{"txId", "txHash", "id"} {
					raw := fields[field]
					if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
						continue
					}
					if json.Unmarshal(raw, &text) == nil && submitHashValid(text) {
						return text, nil
					}
					break
				}
			}
		}
	}
	bare := bytes.TrimSuffix(bytes.TrimPrefix(body, []byte(`"`)), []byte(`"`))
	if submitHashValid(string(bare)) {
		return string(bare), nil
	}
	return "", errSubmitHash
}

func submitHashValid(hash string) bool {
	var data [32]byte
	if len(hash) != hex.EncodedLen(len(data)) {
		return false
	}
	_, err := hex.Decode(data[:], []byte(hash))
	return err == nil
}
