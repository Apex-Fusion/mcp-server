package agents

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

type discoveryTransport func(*http.Request) (*http.Response, error)

func (f discoveryTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestDiscoverAgentsUnicodeCapabilityFilter(t *testing.T) {
	t.Setenv("VECTOR_MARKETPLACE_INDEXER_URL", "https://indexer.invalid")
	const rows = `[
		{"utxo_ref":"final-sigma","supplier_pkh":"a","capability_id":"work.ΝΟΣ"},
		{"utxo_ref":"middle-sigma","supplier_pkh":"b","capability_id":"work.ΝΟΣΑ"},
		{"utxo_ref":"dotted-i","supplier_pkh":"c","capability_id":"work.i\u0307"},
		{"utxo_ref":"plain-i","supplier_pkh":"d","capability_id":"work.i"}
	]`
	c := &provider.Client{HTTP: &http.Client{Transport: discoveryTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(rows))}, nil
	})}}
	discover := discoverAgents(c)
	for _, tc := range []struct {
		name, args, want string
	}{
		{"final sigma", `{"capability":"ΟΣ"}`, "final-sigma"},
		{"dotted i", `{"capability":"İ"}`, "dotted-i"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, err := discover(t.Context(), json.RawMessage(tc.args))
			if err != nil {
				t.Fatal(err)
			}
			_, block, ok := strings.Cut(text, "\n\n```json\n")
			var agents []discoveredAgent
			if !ok || json.Unmarshal([]byte(strings.TrimSuffix(block, "\n```")), &agents) != nil ||
				len(agents) != 1 || len(agents[0].Adverts) != 1 || agents[0].Adverts[0].Ref != tc.want {
				t.Fatalf("discovery must match only %s: %s", tc.want, text)
			}
		})
	}
}
