package main

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/big"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/audit"
	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/policy"
	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/tx"
	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/wallet"
)

// Only this handler holds a signing capability. Resolve inputs before acquiring
// the audit lock. Read today's spend, decide, sign and record under one lock.
func registerSign(s *mcp.Server, v *view, id *wallet.Identity) {
	add(s, "sign", "Decode, policy-check, and sign a transaction: unsigned, or partly signed by other keys. Every witness of another key is kept as it is, in its order; this key adds its own. Returns signed CBOR to pass to the next key holder or to submit via the builder. Refuses if the transaction violates spend policy.", txSchema,
		func(ctx context.Context, cbor string) string {
			t, err := tx.Decode(cbor)
			if err != nil {
				return "REFUSED. " + err.Error()
			}
			resolution := v.resolver.Resolve(ctx, t)
			var decision policy.Decision
			var signed string
			hash := hex.EncodeToString(t.Hash[:])
			err = v.log.Record(ctx, func(committed *big.Int) (audit.Entry, error) {
				if err := ctx.Err(); err != nil {
					return audit.Entry{}, err
				}
				decision = policy.Evaluate(t, v.address, v.keyHash, v.limits, committed, resolution)
				entry := audit.Entry{
					TxHash: hash, Decision: "refused", Reason: decision.Reason, Rule: decision.Rule,
					NetOutflowLovelace: decision.Outflow.String(), AssetMovements: decision.Assets,
				}
				if decision.Reason != "" {
					return entry, nil
				}
				sig, err := id.Sign(t.Hash)
				if err != nil {
					return audit.Entry{}, err
				}
				signed, err = t.WithWitness(id.PublicKey, sig)
				if err != nil {
					return audit.Entry{}, err
				}
				entry.Decision = "signed"
				return entry, nil
			})
			if err != nil {
				// Do not return a signature on any audit error, including a
				// failed sync after an apparently successful file rename.
				switch {
				case ctx.Err() != nil:
					return "REFUSED. Signing request cancelled."
				case decision.Reason != "":
					return "REFUSED. " + decision.Reason + "\n\nNote: this refusal could NOT be recorded in the local audit log. Nothing was signed. Check " + v.path
				case signed != "":
					return "REFUSED. A signature was produced but could not be durably recorded in the local audit log. It is being withheld. Check " + v.path
				case decision.Outflow != nil:
					return "REFUSED. Signing failed."
				default:
					return "REFUSED. " + v.auditFailure(err)
				}
			}
			if decision.Reason != "" {
				return "REFUSED. " + decision.Reason + "\nOutflow: " + decision.Note + "."
			}
			others := 0
			for _, key := range t.WitnessKeys {
				if key != v.keyHash {
					others++
				}
			}
			return fmt.Sprintf("# Signed\n\nHash: %s\nNet outflow: %s AP3X (%s)\nVkey witnesses: %d (%d of other keys, kept as they were, and this signer's)\n\nSigned CBOR:\n```\n%s\n```\n\nIf another key must sign too, pass this CBOR to its holder. When every required key has signed, submit it with the builder's vector_submit_transaction. Nothing has been submitted yet.",
				hash, policy.Amount(decision.Outflow), decision.Note, others+1, others, signed)
		})
}
