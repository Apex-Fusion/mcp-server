package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/audit"
	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/policy"
	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/tx"
)

// These are the two wire schemas of the original stdio server. No tool accepts
// keys, a resolver URL, an audit path or a spend limit from the caller.
const (
	emptySchema = `{"type":"object","properties":{},"$schema":"http://json-schema.org/draft-07/schema#"}`
	txSchema    = `{"type":"object","properties":{"txCbor":{"description":"Hex-encoded CBOR of a transaction: unsigned, or already carrying the vkey witnesses of other keys","type":"string"}},"required":["txCbor"],"$schema":"http://json-schema.org/draft-07/schema#"}`
)

func text(body string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: body}}}
}

func arguments(raw json.RawMessage, needsTx bool) (string, bool) {
	if len(raw) == 0 {
		return "", !needsTx
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(raw, &args) != nil || args == nil {
		return "", false
	}
	if !needsTx {
		return "", true
	}
	var cbor string
	value := args["txCbor"]
	if len(value) == 0 || value[0] != '"' || json.Unmarshal(value, &cbor) != nil {
		return "", false
	}
	return cbor, true
}

func add(server *mcp.Server, name, description, schema string, handle func(context.Context, string) string) {
	server.AddTool(&mcp.Tool{Name: "vector_signer_" + name, Description: description, InputSchema: json.RawMessage(schema)},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			cbor, valid := arguments(req.Params.Arguments, schema == txSchema)
			if !valid {
				result := text("MCP error -32602: Invalid arguments for tool " + req.Params.Name)
				result.IsError = true
				return result, nil
			}
			return text(handle(ctx, cbor)), nil
		})
}

// Neither a private key nor a signing function is available to preview tools.
type view struct {
	address, keyHash, publicKey, source string
	endpoint, resolution, path          string
	limits                              policy.Limits
	log                                 *audit.Log
}

func registerReadOnly(s *mcp.Server, v *view) {
	add(s, "get_address", "Get this signer's wallet address. Pass it to the builder as changeAddress when building a transaction.", emptySchema,
		func(context.Context, string) string {
			return "Signer address: " + v.address + "\nKey source: " + v.source
		})
	add(s, "get_public_key", "Get this signer's Ed25519 public key (hex) and its key hash (blake2b-224, hex). Neither is secret. Use them where an identity record or a transaction must name this key, for example as the controller key or a listed key of a did:vector record.", emptySchema,
		func(context.Context, string) string {
			return fmt.Sprintf("Public key (Ed25519, hex): %s\nKey hash (blake2b-224, hex): %s\nAddress: %s", v.publicKey, v.keyHash, v.address)
		})
	add(s, "decode_transaction", "Decode a transaction (unsigned, or already carrying witnesses of other keys) and report what it would move, without signing it. Use this to show a human what is about to be signed.", txSchema, v.preview)
	add(s, "get_spend_limits", "Report this signer's spend limits, how much of today's budget is committed, the rule that counts the outflow, and recent signing decisions.", emptySchema,
		func(context.Context, string) string { return v.spendLimits() })
}

func (v *view) preview(ctx context.Context, cbor string) string {
	t, err := tx.Decode(cbor)
	if err != nil {
		return "Could not decode the transaction: " + err.Error()
	}
	resolution := policy.Resolve(ctx, v.endpoint, t)
	snapshot, err := v.log.Read()
	if err != nil {
		return "Could not check spend policy: the audit log is unreadable. Check " + v.path
	}
	d := policy.Evaluate(t, v.address, v.keyHash, v.limits, snapshot.Committed, resolution)
	var b strings.Builder
	fmt.Fprintf(&b, "# Transaction preview (read-only)\n\nHash: %x\nInputs: %d\nFee: %s AP3X\nMinted assets: %d\nVkey witnesses already present: ",
		t.Hash, len(t.Inputs), coins(t.Fee), t.Minted)
	if len(t.WitnessKeys) == 0 {
		b.WriteString("none")
	} else {
		fmt.Fprintf(&b, "%d (key hashes %s", len(t.WitnessKeys), strings.Join(t.WitnessKeys, ", "))
		if slices.Contains(t.WitnessKeys, v.keyHash) {
			b.WriteString(", this signer's key among them")
		}
		b.WriteByte(')')
	}
	b.WriteString("\n\nOutputs:\n")
	if len(t.Outputs) == 0 {
		b.WriteString("  (none)\n")
	}
	for i, output := range t.Outputs {
		label := "[outgoing]"
		if output.Address == v.address {
			label = "[change]  "
		}
		fmt.Fprintf(&b, "  %d. %s %s AP3X", i, label, coins(output.Lovelace))
		if output.Assets != 0 {
			fmt.Fprintf(&b, " + %d asset(s)", output.Assets)
		}
		fmt.Fprintf(&b, "\n     %s\n", output.Address)
	}
	fmt.Fprintf(&b, "\n**Net outflow: %s AP3X** (%s)\nAssets leaving: %d\n\nPolicy: would be ", policy.Amount(d.Outflow), d.Note, d.Assets)
	if d.Reason != "" {
		b.WriteString("REFUSED - " + d.Reason)
	} else {
		b.WriteString("ALLOWED")
	}
	return b.String()
}

func coins(n uint64) string { return policy.Amount(new(big.Int).SetUint64(n)) }

func (v *view) spendLimits() string {
	snapshot, err := v.log.Read()
	if err != nil {
		return "Cannot determine the daily budget: the audit log is unreadable. Check " + v.path
	}
	remaining := new(big.Int).Sub(v.limits.Daily, snapshot.Committed)
	if remaining.Sign() < 0 {
		remaining.SetInt64(0)
	}
	rule := "every output not to this signer, plus the fee"
	if v.endpoint != "" {
		rule = "the value of this signer's own inputs, less the change back to it, and at least the whole fee; every output not to this signer plus the fee when the inputs cannot be resolved"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Signer spend limits\n\nPer transaction: %s AP3X\nDaily:           %s AP3X\nCommitted today: %s AP3X\nRemaining today: %s AP3X\n\nInput resolution: %s\nOutflow rule: %s\nAudit log: %s\n\n",
		policy.Amount(v.limits.PerTx), policy.Amount(v.limits.Daily), policy.Amount(snapshot.Committed), policy.Amount(remaining), v.resolution, rule, v.path)
	if len(snapshot.Recent) == 0 {
		b.WriteString("No decisions recorded yet.")
	} else {
		b.WriteString("Recent decisions:")
		for _, e := range snapshot.Recent {
			amount, ok := new(big.Int).SetString(e.NetOutflowLovelace, 10)
			if !ok {
				return "Cannot read the audit log. Check " + v.path
			}
			fmt.Fprintf(&b, "\n  %s %s %s AP3X %.16s...", e.Timestamp, strings.ToUpper(e.Decision), policy.Amount(amount), e.TxHash)
			if e.Reason != "" {
				fmt.Fprintf(&b, " (%s)", e.Reason)
			}
		}
	}
	b.WriteString("\n\nNote: the daily total counts signed transactions at signing time. The signer never submits and cannot observe whether a submit later succeeded, so a failed submit still counts against the budget.")
	return b.String()
}
