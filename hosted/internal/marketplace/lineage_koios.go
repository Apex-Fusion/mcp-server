package marketplace

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const (
	escrowPageSize = 100
	escrowRowLimit = 5_000
	escrowTxBatch  = 1_000 // Koios caps each result list at 1,000 rows.

	escrowFloodResidual = "Only a flood of decoys leaves that many (anyone can lock an output at the escrow address that copies this escrow's public prompt hash), " +
		"and these tools cannot tell the escrow's own output from them: they cannot build its Accept or its Reclaim while it lasts. " +
		"If the supplier has submitted, the accept clock is running: Accept must land within 600 s of the supplier's Submit; after that the supplier may Release and keep everything locked (price + both bonds + any floor excess). " +
		"These tools cannot help within that window; the marketplace buyer SDK (agents-marketplace, acceptResult) can build the Accept."
)

type koiosEscrowRef struct {
	Hash  string  `json:"tx_hash"`
	Index *uint32 `json:"tx_index"`
}

func (r koiosEscrowRef) ref() (escrowOutputRef, bool) {
	if r.Index == nil {
		return escrowOutputRef{}, false
	}
	return newEscrowOutputRef(r.Hash, *r.Index)
}

type koiosEscrowRow struct {
	koiosEscrowRef
	Address string `json:"address"`
	Value   string `json:"value"`
	Spent   *bool  `json:"is_spent"`
	Inline  *struct {
		Bytes string `json:"bytes"`
	} `json:"inline_datum"`
}

func (r koiosEscrowRow) lovelace() (int64, bool) {
	value, err := strconv.ParseUint(r.Value, 10, 63)
	return int64(value), err == nil
}

func (r koiosEscrowRow) escrowDatum(identity bool) (escrowDatum, error) {
	if r.Inline == nil {
		return escrowDatum{}, errors.New("no inline datum")
	}
	raw, err := hex.DecodeString(r.Inline.Bytes)
	if err != nil {
		return escrowDatum{}, err
	}
	return decodeEscrowDatum(raw, identity)
}

func readEscrowKoiosRoot(ctx context.Context, c *provider.Client, ref escrowOutputRef) (koiosEscrowRow, error) {
	rows, err := marketKoiosList[koiosEscrowRow](ctx, c, "utxo_info", map[string]any{"_utxo_refs": []string{ref.String()}, "_extended": true})
	if err != nil {
		return koiosEscrowRow{}, fmt.Errorf("Could not read escrow %s: %w", ref, err)
	}
	found := -1
	for i, row := range rows {
		if at, ok := row.ref(); ok && at == ref {
			if found >= 0 {
				observe.Fail(ctx)
				return koiosEscrowRow{}, fmt.Errorf("Koios utxo_info returned more than one row for escrow %s.", ref)
			}
			found = i
		}
	}
	if found < 0 {
		return koiosEscrowRow{}, fmt.Errorf("Escrow %s not found on the ledger.", ref)
	}
	return rows[found], nil
}

func readEscrowCandidates(ctx context.Context, c *provider.Client, root escrowCandidate, lovelace int64, credential, exactAddress, prompt string, identity bool) ([]escrowCandidate, error) {
	body := map[string]any{"_payment_credentials": []string{credential}, "_extended": true}
	query := url.Values{
		"order":                {"tx_hash.asc,tx_index.asc"},
		"inline_datum->>bytes": {"like.*" + prompt + "*"},
	}
	var candidates []escrowCandidate
	seen := make(map[escrowOutputRef]struct{})
	for offset := 0; ; {
		limit := min(escrowPageSize, escrowRowLimit-offset)
		query.Set("offset", strconv.Itoa(offset))
		query.Set("limit", strconv.Itoa(limit))
		page, err := marketKoiosList[koiosEscrowRow](ctx, c, "credential_utxos?"+query.Encode(), body)
		if err != nil {
			return nil, err
		}
		offset += len(page)
		if offset >= escrowRowLimit {
			return nil, fmt.Errorf("Koios credential_utxos: %d or more outputs matched; refusing to read them all. %s", escrowRowLimit, escrowFloodResidual)
		}
		for _, row := range page {
			at, ok := row.ref()
			if !ok || at == root.ref {
				continue
			}
			if _, duplicate := seen[at]; duplicate {
				continue
			}
			seen[at] = struct{}{}
			if row.Spent != nil && *row.Spent {
				continue
			}
			if value, ok := row.lovelace(); !ok || value != lovelace {
				continue
			}
			if identity && row.Address != exactAddress || !identity && escrowAddressCredential(row.Address) != credential {
				continue
			}
			datum, err := row.escrowDatum(identity)
			if err == nil && datum.carries(root.datum) {
				candidates = append(candidates, escrowCandidate{ref: at, datum: datum})
			}
		}
		if len(page) < limit {
			return candidates, nil
		}
	}
}

type koiosEscrowTx struct {
	Hash          string `json:"tx_hash"`
	ValidContract *bool  `json:"valid_contract"`
	Inputs        []struct {
		koiosEscrowRef
		Payment struct {
			Address    string `json:"bech32"`
			Credential string `json:"cred"`
		} `json:"payment_addr"`
	} `json:"inputs"`
}

// A known transaction with no matching inputs maps to an empty list. A
// transaction Koios does not know is absent. These are distinct proof results.
func readEscrowInputs(ctx context.Context, c *provider.Client, hashes []string, credential string) (map[string][]escrowOutputRef, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	wanted := make(map[string]struct{}, len(hashes))
	unique := hashes[:0]
	for _, hash := range hashes {
		if _, seen := wanted[hash]; !seen {
			wanted[hash] = struct{}{}
			unique = append(unique, hash)
		}
	}
	result := make(map[string][]escrowOutputRef, len(unique))
	for batch := range slices.Chunk(unique, escrowTxBatch) {
		// Both flags are necessary for Koios to include the spent inputs.
		body := map[string]any{"_tx_hashes": batch, "_inputs": true, "_assets": true}
		rows, err := marketKoiosList[koiosEscrowTx](ctx, c, "tx_info", body)
		if err != nil {
			return nil, err
		}
		for _, tx := range rows {
			hash := strings.ToLower(tx.Hash)
			if _, asked := wanted[hash]; !asked {
				continue
			}
			if _, duplicate := result[hash]; duplicate {
				observe.Fail(ctx)
				return nil, errors.New("Koios tx_info: duplicate transaction")
			}
			if tx.ValidContract != nil && !*tx.ValidContract {
				// A failed script transaction does not spend its ordinary inputs.
				result[hash] = nil
				continue
			}
			if len(tx.Inputs) == 0 {
				observe.Fail(ctx)
				return nil, errors.New("Koios tx_info: response has no inputs")
			}
			var inputs []escrowOutputRef
			for _, input := range tx.Inputs {
				if !strings.EqualFold(input.Payment.Credential, credential) || escrowAddressCredential(input.Payment.Address) != credential {
					continue
				}
				if ref, ok := input.ref(); ok {
					inputs = append(inputs, ref)
				}
			}
			result[hash] = inputs
		}
	}
	return result, nil
}
