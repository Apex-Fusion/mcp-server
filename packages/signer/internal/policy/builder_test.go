package policy

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/address"
	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/tx"
)

var update = flag.Bool("update", false, "write the spends in testdata/builder-spend.txt again")

// TestBuilderTransactions reads each transaction that the replay test of the
// hosted builders records. Each line of the table names a transaction and the
// address of one key that signs it. The two amounts are the lovelace that
// leaves this address: with its inputs read from the node, and the upper bound
// without a node. A builder change must not hide a spend from the signer.
func TestBuilderTransactions(t *testing.T) {
	const table = "testdata/builder-spend.txt"
	recorded := filepath.Join("..", "..", "..", "..", "hosted", "internal", "tools", "testdata")
	node := recordedNode(t, filepath.Join(recorded, "ledger.json"))
	resolver, err := NewResolver(node, "", false)
	if err != nil {
		t.Fatal(err)
	}
	transactions := make(map[string]*tx.Transaction)
	answers, err := filepath.Glob(filepath.Join(recorded, "answers", "*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range answers {
		answer, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		_, text, built := strings.Cut(string(answer), "**Unsigned TX CBOR:**\n```\n")
		if !built {
			continue
		}
		name := strings.TrimSuffix(filepath.Base(path), ".txt")
		cbor, _, _ := strings.Cut(text, "\n")
		transaction, err := tx.Decode(cbor)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		signed, err := transaction.WithWitness(make([]byte, 32), make([]byte, 64))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if again, err := tx.Decode(signed); err != nil || again.Hash != transaction.Hash {
			t.Fatalf("%s: a signature changes the transaction: %v", name, err)
		}
		transactions[name] = transaction
	}

	want, err := os.ReadFile(table)
	if err != nil {
		t.Fatal(err)
	}
	most := big.NewInt(math.MaxInt64)
	limits := Limits{PerTx: most, Daily: most, AllowFallback: true}
	listed := make(map[string]bool)
	var got strings.Builder
	for line := range strings.Lines(string(want)) {
		fields := strings.Fields(line)
		name, owner := fields[0], fields[1]
		transaction := transactions[name]
		key, ok := address.PaymentKeyHash(owner)
		if transaction == nil || !ok {
			t.Fatalf("no recorded transaction or no key for %q", line)
		}
		listed[name] = true
		resolution := resolver.Resolve(t.Context(), transaction)
		if !resolution.resolved {
			t.Fatalf("%s: %s", name, resolution.why)
		}
		read := Evaluate(transaction, owner, key, limits, new(big.Int), resolution)
		blind := Evaluate(transaction, owner, key, limits, new(big.Int), Resolution{})
		if read.Reason != "" || blind.Reason != "" {
			t.Errorf("%s: %s %s", name, read.Reason, blind.Reason)
		}
		row := fmt.Sprintf("%s %s %s %s\n", name, owner, read.Outflow, blind.Outflow)
		if row != line && !*update {
			t.Errorf("spend changed\n got: %swant: %s", row, line)
		}
		got.WriteString(row)
	}
	for name := range transactions {
		if !listed[name] {
			t.Errorf("%s has no line in %s. Add one for each key that signs it.", name, table)
		}
	}
	if *update {
		if err := os.WriteFile(table, []byte(got.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// recordedNode answers as Ogmios does, from the outputs of the replay ledger.
func recordedNode(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	type reference struct {
		Transaction struct{ ID string }
		Index       uint64
	}
	var ledger struct{ Outputs []json.RawMessage }
	if err := json.Unmarshal(raw, &ledger); err != nil {
		t.Fatal(err)
	}
	outputs := make(map[reference]json.RawMessage)
	for _, output := range ledger.Outputs {
		var ref reference
		if err := json.Unmarshal(output, &ref); err != nil {
			t.Fatal(err)
		}
		outputs[ref] = output
	}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var query struct {
			Params struct{ OutputReferences []reference }
		}
		if err := json.NewDecoder(r.Body).Decode(&query); err != nil {
			t.Error(err)
		}
		var rows []string
		for _, ref := range query.Params.OutputReferences {
			if output, ok := outputs[ref]; ok {
				rows = append(rows, string(output))
			}
		}
		w.Write(rpcResult(rows...))
	}))
	t.Cleanup(node.Close)
	return node.URL
}
