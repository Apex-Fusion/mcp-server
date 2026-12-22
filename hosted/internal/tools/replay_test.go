package tools

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/contract"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/jury"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

var update = flag.Bool("update", false, "write the answers in testdata again")

// world is the synthetic ledger and the settings of a server that reads it.
// The scripts are the deployed contracts.
type world struct {
	Start       time.Time
	Parameters  json.RawMessage
	Environment map[string]string
	Deployments map[string]map[string]string
	Outputs     []output
}

type output struct {
	Transaction struct{ ID string }
	Index       int
	Address     string
	wire        json.RawMessage
}

func (o *output) UnmarshalJSON(raw []byte) error {
	type fields output
	o.wire = bytes.Clone(raw)
	return json.Unmarshal(raw, (*fields)(o))
}

type call struct {
	Name, Tool, Deployment string
	Now                    int64 // Unix milliseconds
	Slot                   int64 // the chain tip, if it is not the slot of Now
	Args                   json.RawMessage
	Ledger                 []int // the outputs that exist, as indices of world.Outputs
	Replies                map[string]struct {
		Status int
		Body   json.RawMessage
	}
	Units json.RawMessage // the verdict of the node on evaluateTransaction
}

// TestReplay sends one recorded input for each transaction builder, and for the
// reads that lead to them, to the real handlers. The clock, the ledger and the
// provider replies are fixed, so only a code change can change an answer. Each
// build runs the contract scripts. Review every line that -update changes: the
// answers hold the transactions that users sign.
func TestReplay(t *testing.T) {
	var w world
	var calls []call
	load(t, "ledger.json", &w)
	load(t, "calls.json", &calls)
	for name, value := range w.Environment {
		t.Setenv(name, value)
	}
	chain := &upstream{world: &w}
	client := &provider.Client{HTTP: &http.Client{Transport: chain}, OgmiosURL: "http://node.test", KoiosURL: "http://koios.test"}
	deployments := make(map[string]*deployment.Deployment)
	handlers := make(map[string]map[string]server.Handler)
	for name, settings := range w.Deployments {
		d, err := deployment.Load(func(key string) string { return settings[key] })
		if err != nil {
			t.Fatal(err)
		}
		if handlers[name], err = Load(client, d); err != nil {
			t.Fatal(err)
		}
		deployments[name] = d
	}
	// The jury family loads its manifests once for the process. Load them
	// before the bubble, which must not share the channel of that load.
	chain.call = &call{Name: "readiness"}
	for i := range w.Outputs {
		chain.call.Ledger = append(chain.call.Ledger, i)
	}
	if module1, jurors, err := jury.Ready(t.Context(), client, deployments["mainnet"]); err != nil || !module1 || !jurors {
		t.Fatalf("the recorded Module-1 and jury deployments are not ready: %v", err)
	}
	rules := toolArguments(t)
	answers := make(map[string]string)
	built := make(map[string]bool)
	// The clock of a bubble only goes forward, so the calls stay in order.
	synctest.Test(t, func(t *testing.T) {
		for i := range calls {
			c := &calls[i]
			time.Sleep(time.Until(time.UnixMilli(c.Now)))
			args, err := rules[c.Tool].Parse(c.Tool, c.Args)
			if err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
			ask := func(deployment string, c *call) string {
				chain.call = c
				text, err := handlers[deployment][c.Tool](t.Context(), args)
				if err != nil {
					t.Fatalf("%s: %v", c.Name, err)
				}
				return text
			}
			answer := ask(c.Deployment, c)
			answers[c.Name] = answer
			if built[c.Tool] || !strings.Contains(answer, "**Unsigned TX CBOR:**\n```\n") {
				continue
			}
			built[c.Tool] = true

			if text := ask("none", c); text != answer && !strings.Contains(text, "The identity registry is not configured on this server") {
				t.Errorf("%s without an identity deployment: %s", c.Name, text)
			}
			var wallet struct{ ChangeAddress string }
			if err := json.Unmarshal(c.Args, &wallet); err != nil {
				t.Fatal(err)
			}
			broke := *c
			broke.Ledger = slices.DeleteFunc(slices.Clone(c.Ledger), func(i int) bool { return w.Outputs[i].Address == wallet.ChangeAddress })
			if text := ask(c.Deployment, &broke); !strings.Contains(text, "No UTxOs found at "+wallet.ChangeAddress) {
				t.Errorf("%s with an empty wallet: %s", c.Name, text)
			}
		}
	})
	for name, answer := range answers {
		compare(t, filepath.Join("answers", name+".txt"), answer)
	}
	for name := range rules {
		if strings.HasPrefix(name, "vector_build_") && !built[name] {
			t.Errorf("no recorded transaction for %s", name)
		}
	}
}

// A model reads these texts to correct its own call.
func TestInvalidArguments(t *testing.T) {
	var inputs []struct {
		Tool string
		Args json.RawMessage
	}
	load(t, "invalid.json", &inputs)
	rules := toolArguments(t)
	var got strings.Builder
	for _, in := range inputs {
		_, err := rules[in.Tool].Parse(in.Tool, in.Args)
		fmt.Fprintf(&got, "%s %s\n%v\n\n", in.Tool, in.Args, err)
	}
	compare(t, "invalid.txt", got.String())
}

func toolArguments(t *testing.T) map[string]*contract.Arguments {
	t.Helper()
	var schemas map[string]struct{ InputSchema json.RawMessage }
	if err := json.Unmarshal(contract.ToolSchemas, &schemas); err != nil {
		t.Fatal(err)
	}
	rules := make(map[string]*contract.Arguments, len(schemas))
	for name, tool := range schemas {
		args, err := contract.Compile(tool.InputSchema)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		rules[name] = args
	}
	return rules
}

func load(t *testing.T, name string, target any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func compare(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got == string(raw) {
		return
	}
	is, was := strings.Split(got, "\n"), strings.Split(string(raw), "\n")
	line := 0
	for line < min(len(is), len(was))-1 && is[line] == was[line] {
		line++
	}
	t.Errorf("%s:%d changed\n got: %.400s\nwant: %.400s", path, line+1, is[line], was[line])
}

// upstream is the node, Koios, the marketplace indexer and the identity
// gateway of one call.
type upstream struct {
	*world
	call *call
}

func (u *upstream) RoundTrip(r *http.Request) (*http.Response, error) {
	var body []byte
	if r.Body != nil {
		defer r.Body.Close()
		var err error
		if body, err = io.ReadAll(r.Body); err != nil {
			return nil, err
		}
	}
	if r.URL.Host == "node.test" {
		result, err := u.node(body)
		if err != nil {
			return nil, err
		}
		return respond(http.StatusOK, map[string]any{"jsonrpc": "2.0", "result": result})
	}
	if r.URL.Path == "/api/v1/asset_utxos" {
		// Koios lags. Every token search must also work from the node alone.
		return respond(http.StatusOK, []any{})
	}
	key := r.Method + " " + r.URL.RequestURI()
	if len(body) != 0 {
		key += " " + string(body)
	}
	reply, ok := u.call.Replies[key]
	if !ok {
		return nil, fmt.Errorf("%s: no recorded reply for %s", u.call.Name, key)
	}
	return respond(reply.Status, reply.Body)
}

func (u *upstream) node(body []byte) (any, error) {
	var query struct {
		Method string
		Params struct {
			Addresses        []string
			OutputReferences []output
			Scripts          []string
		}
	}
	if err := json.Unmarshal(body, &query); err != nil {
		return nil, err
	}
	switch query.Method {
	case "queryNetwork/startTime":
		return u.Start, nil
	case "queryNetwork/tip":
		slot := u.call.Slot
		if slot == 0 {
			slot = (u.call.Now - u.Start.UnixMilli()) / 1000
		}
		return map[string]any{"slot": slot, "id": strings.Repeat("ab", 32)}, nil
	case "queryLedgerState/protocolParameters":
		return u.Parameters, nil
	case "queryLedgerState/rewardAccountSummaries":
		return []any{map[string]any{"credential": query.Params.Scripts[0], "rewards": map[string]any{"ada": map[string]int{"lovelace": 5000}}}}, nil
	case "queryLedgerState/utxo":
		found := []json.RawMessage{}
		for _, i := range u.call.Ledger {
			o := u.Outputs[i]
			if slices.Contains(query.Params.Addresses, o.Address) || slices.ContainsFunc(query.Params.OutputReferences, func(ref output) bool {
				return ref.Transaction == o.Transaction && ref.Index == o.Index
			}) {
				found = append(found, o.wire)
			}
		}
		return found, nil
	case "evaluateTransaction":
		if u.call.Units != nil {
			return u.call.Units, nil
		}
	}
	return nil, fmt.Errorf("%s: unexpected node query %s", u.call.Name, query.Method)
}

func respond(status int, value any) (*http.Response, error) {
	raw, err := json.Marshal(value)
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(raw))}, err
}
