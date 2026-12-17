package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
)

const (
	defaultGatewayURL  = "https://id.vector.apexfusion.org"
	gatewayAnswerLimit = 1 << 20
	gatewayTimeout     = 15 * time.Second
)

// CanonicalDID matches the canonical did:vector identifier, not the legacy DID.
var CanonicalDID = regexp.MustCompile(`^did:vector:[0-9a-f]{64}$`)

// ResolutionOptions are forwarded to the gateway for validation. A non-nil
// pointer preserves an option that the caller explicitly sets to "".
type ResolutionOptions struct {
	VersionID, VersionTime *string
}

// GatewayAnswer carries both the wire text and the fields that readers use.
type GatewayAnswer struct {
	Status int
	Body   string
	Result ResolutionResult
}

// ResolutionResult is the parsed resolution envelope. Only Document can be nil.
type ResolutionResult struct {
	Document, ResolutionMetadata, DocumentMetadata map[string]any
}

// IdentityGatewayURL reads the operator's setting at call time.
func IdentityGatewayURL() string {
	base := os.Getenv("VECTOR_IDENTITY_GATEWAY_URL")
	if base == "" {
		base = defaultGatewayURL
	}
	return strings.TrimRight(base, "/")
}

var didPathEscapes = strings.NewReplacer(
	"$", "%24", "&", "%26", "+", "%2B", "=", "%3D", "@", "%40",
	"%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*",
)

// ResolveDID reads a resolution result, including one with an HTTP error
// status. Transport and parse failures never quote the endpoint or body.
func ResolveDID(ctx context.Context, did string, opts ResolutionOptions) (GatewayAnswer, error) {
	// The entire DID is one path segment. Leave its separators as colons.
	endpoint := IdentityGatewayURL() + "/1.0/identifiers/" + didPathEscapes.Replace(url.PathEscape(did))
	query := url.Values{}
	if opts.VersionID != nil {
		query.Set("versionId", *opts.VersionID)
	}
	if opts.VersionTime != nil {
		query.Set("versionTime", *opts.VersionTime)
	}
	if len(query) != 0 {
		endpoint += "?" + query.Encode()
	}
	headers := http.Header{"Accept": {"application/did-resolution"}, "User-Agent": {"vector-mcp-builder"}}
	status, raw, err := outbound.Fetch(ctx, http.MethodGet, endpoint, headers, nil, gatewayAnswerLimit, gatewayTimeout)
	if err != nil {
		switch {
		case errors.Is(err, outbound.ErrTooLarge):
			return GatewayAnswer{}, fmt.Errorf("the identity gateway answer is over %d bytes", gatewayAnswerLimit)
		case status != 0 && !errors.Is(err, outbound.ErrRedirect):
			return GatewayAnswer{}, errors.New("the identity gateway answer could not be read in full (network error or timeout)")
		default:
			return GatewayAnswer{}, errors.New("the identity gateway could not be reached (network error or timeout)")
		}
	}

	// The gateway reader in the TypeScript builder decodes UTF-8 and drops a BOM.
	raw = bytes.TrimPrefix(raw, []byte("\ufeff"))
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return GatewayAnswer{}, fmt.Errorf("the identity gateway answered HTTP %d without a resolution result (the answer is not JSON)", status)
	}
	envelope, _ := value.(map[string]any)
	document, hasDocument := envelope["didDocument"]
	doc, docIsObject := document.(map[string]any)
	resolutionMeta, resolutionIsObject := envelope["didResolutionMetadata"].(map[string]any)
	docMeta, metaIsObject := envelope["didDocumentMetadata"].(map[string]any)
	if !hasDocument || document != nil && !docIsObject || !resolutionIsObject || !metaIsObject {
		return GatewayAnswer{}, fmt.Errorf("the identity gateway answered HTTP %d with JSON that is not a DID resolution result", status)
	}
	return GatewayAnswer{Status: status, Body: string(raw), Result: ResolutionResult{
		Document: doc, ResolutionMetadata: resolutionMeta, DocumentMetadata: docMeta,
	}}, nil
}

// ResolutionError formats the error in a resolution result, or "" when absent.
func ResolutionError(result ResolutionResult) string {
	message, _ := resolutionError(result)
	return message
}

func resolutionError(result ResolutionResult) (string, bool) {
	value := result.ResolutionMetadata["error"]
	switch v := value.(type) {
	case nil:
		return "", false
	case bool:
		if !v {
			return "", false
		}
	case string:
		if v == "" {
			return "", false
		}
	case float64:
		if v == 0 {
			return "", false
		}
	}
	problem, _ := value.(map[string]any)
	kind := "unknown error"
	if s, ok := problem["type"].(string); ok {
		kind = strings.Replace(s, "https://www.w3.org/ns/did#", "", 1)
	}
	if title, ok := problem["title"].(string); ok && title != "" {
		return kind + ": " + title, true
	}
	return kind, true
}
