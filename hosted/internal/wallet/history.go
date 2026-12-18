package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const historyRoute = "address_txs"

func walletKoiosError(method string, err error) error {
	reason := strings.TrimPrefix(err.Error(), "Koios "+method+": ")
	if reason == "null response" {
		reason = "invalid response"
	}
	return errors.New("Koios request failed (" + method + "): " + reason)
}

type walletHistoryRow struct {
	Hash      string      `json:"tx_hash"`
	Block     json.Number `json:"block_height"`
	BlockTime json.Number `json:"block_time"`
	Timestamp json.Number `json:"tx_timestamp"`
	Fee       json.Number `json:"fee"`
}

type walletHistoryEntry struct {
	hash, when string
	block, fee uint64
}

func getWalletHistory(c *provider.Client, explorer string) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var p struct {
			Address string   `json:"address"`
			Limit   *float64 `json:"limit"`
			Offset  float64  `json:"offset"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return "", err
		}
		limit := 20.0
		if p.Limit != nil {
			limit = *p.Limit
		}
		entries, err := walletHistory(ctx, c, p.Address, p.Offset, limit)
		if err != nil {
			return render.Failure("get transaction history", err,
				"Ensure the configured Koios endpoint is reachable", "Verify the address is valid", "Check the block explorer for this address"), nil
		}
		if len(entries) == 0 {
			return "No transactions found for " + p.Address, nil
		}
		var text strings.Builder
		fmt.Fprintf(&text, "# Transaction History for %s\n\nShowing %d transaction(s) (offset: %g):", p.Address, len(entries), p.Offset)
		for i, tx := range entries {
			fmt.Fprintf(&text, "\n\n%d. %s\n   Block: %d | Time: %s | Fee: %s AP3X", i+1, tx.hash, tx.block, tx.when, walletAP3X(strconv.FormatUint(tx.fee, 10)))
		}
		fmt.Fprintf(&text, "\n\n[View on Explorer](%s/address/%s)", explorer, url.PathEscape(p.Address))
		return text.String(), nil
	}
}

func walletHistory(ctx context.Context, c *provider.Client, address string, offset, limit float64) ([]walletHistoryEntry, error) {
	if c.KoiosURL == "" {
		return nil, errors.New("Koios URL is not configured. Transaction history requires Koios indexer. Set VECTOR_KOIOS_URL in your environment.")
	}
	body := struct {
		Addresses []string `json:"_addresses"`
		After     uint64   `json:"_after_block_height"`
	}{Addresses: []string{address}}
	var rows []walletHistoryRow
	if err := c.Koios(ctx, historyRoute, body, &rows); err != nil {
		return nil, walletKoiosError(historyRoute, err)
	}
	n := float64(len(rows))
	page := rows[int(min(offset, n)):int(min(offset+limit, n))]
	if len(page) == 0 {
		return nil, nil
	}
	entries, ok := walletHistoryEntries(page, nil)
	if !ok {
		return nil, errors.New("Koios request failed (address_txs): invalid response")
	}
	hashes := make([]string, len(entries))
	for i, row := range entries {
		hashes[i] = row.hash
	}
	var details []walletHistoryRow
	if err := c.Koios(ctx, "tx_info", map[string][]string{"_tx_hashes": hashes}, &details); err == nil && len(details) <= len(entries) {
		if enriched, ok := walletHistoryEntries(details, hashes); ok {
			return enriched, nil
		}
	}
	// The detail request is optional. Keep the verified address page when
	// Koios cannot supply usable details for it.
	return entries, nil
}

func walletHistoryEntries(rows []walletHistoryRow, requested []string) ([]walletHistoryEntry, bool) {
	entries := make([]walletHistoryEntry, 0, len(rows))
	for _, row := range rows {
		if !validWalletHash(row.Hash) || requested != nil && !slices.Contains(requested, row.Hash) {
			return nil, false
		}
		tx := walletHistoryEntry{hash: row.Hash}
		if row.Block != "" {
			block, err := strconv.ParseUint(row.Block.String(), 10, 64)
			if err != nil {
				return nil, false
			}
			tx.block = block
		}
		stamp := row.BlockTime
		if requested != nil {
			if row.Timestamp != "" && row.Timestamp != "0" {
				stamp = row.Timestamp
			}
			if row.Fee != "" {
				fee, err := strconv.ParseUint(row.Fee.String(), 10, 64)
				if err != nil {
					return nil, false
				}
				tx.fee = fee
			}
		}
		if stamp != "" {
			seconds, err := stamp.Float64()
			if err != nil || math.Abs(seconds) > 8.64e12 {
				return nil, false
			}
			if seconds != 0 {
				tx.when = render.ISO(int64(seconds * 1000))
			}
		}
		entries = append(entries, tx)
	}
	return entries, true
}
