package wallet

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const submitWalletTips = "\n\n**Troubleshooting Tips:**\n" +
	"1. Ensure the CBOR is a fully signed transaction, not an unsigned one\n" +
	"2. A transaction can only be submitted once - check the explorer if unsure\n" +
	"3. Verify the submit endpoint is reachable"

func submitWallet(c *provider.Client, explorer string) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var p struct {
			CBOR string `json:"signedTxCbor"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return "", err
		}
		if err := checkWalletTxSize("signedTxCbor", p.CBOR); err != nil {
			return "Failed to submit transaction: " + err.Error() + submitWalletTips, nil
		}
		signed, err := hex.DecodeString(p.CBOR)
		if err != nil || len(signed) == 0 {
			return "Failed to submit transaction: signedTxCbor is not hex of whole bytes." + submitWalletTips, nil
		}
		hash, err := c.Submit(ctx, signed)
		if err != nil {
			return "Failed to submit transaction: " + err.Error() + submitWalletTips, nil
		}
		return "# Transaction Submitted\n\nTransaction Hash: " + hash + "\n\n" + walletExplorerTx(explorer, hash), nil
	}
}

func walletExplorerTx(explorer, hash string) string {
	return "[View on Explorer](" + explorer + "/transaction/" + hash + ")"
}

type confirmation struct {
	Hash    string  `json:"txHash"`
	Seconds float64 `json:"timeoutSeconds"`
}

func (p confirmation) budget() time.Duration { return time.Duration(p.Seconds * float64(time.Second)) }

func (p confirmation) pending(explorer string) string {
	return fmt.Sprintf("# Not Confirmed Yet\n\nTransaction %s did not appear on-chain within %gs.\n\nThis does not mean it failed - it may still be pending. Check the explorer.\n\n%s", p.Hash, p.Seconds, walletExplorerTx(explorer, p.Hash))
}

const badConfirmationHash = "Failed to check transaction status: txHash must be 64 hex characters."

// ConfirmationQueue gives a queued call the same deadline and result as an in-flight poll.
func ConfirmationQueue(raw json.RawMessage) (time.Duration, func() string) {
	p := confirmation{Seconds: 120}
	if json.Unmarshal(raw, &p) != nil || !validWalletHash(p.Hash) {
		return 0, func() string { return badConfirmationHash }
	}
	return p.budget(), func() string { return p.pending(explorerURL()) }
}

func awaitWallet(c *provider.Client, explorer string) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		p := confirmation{Seconds: 120}
		if err := json.Unmarshal(raw, &p); err != nil {
			return "", err
		}
		if !validWalletHash(p.Hash) {
			return badConfirmationHash, nil
		}
		confirmed, err := waitWalletTx(ctx, c, p.Hash, p.budget(), 3*time.Second)
		if err != nil {
			return "Failed to check transaction status: " + err.Error(), nil
		}
		if confirmed {
			return "# Transaction Confirmed\n\nTransaction Hash: " + p.Hash + "\n\n" + walletExplorerTx(explorer, p.Hash), nil
		}
		return p.pending(explorer), nil
	}
}

// The budget covers queue time, requests and sleeps. A transport error before it expires
// means the status could not be checked. Expiry of this tool's own budget
// instead means the wait is over, not that the transaction failed.
func waitWalletTx(ctx context.Context, c *provider.Client, hash string, budget, interval time.Duration) (bool, error) {
	watch, cancel := context.WithDeadlineCause(ctx, observe.Entered(ctx).Add(budget), observe.WaitElapsed)
	defer cancel()
	var pause *time.Timer
	for watch.Err() == nil {
		confirmed, err := checkWalletTx(watch, c, hash)
		if watch.Err() != nil {
			break
		}
		if confirmed || err != nil {
			return confirmed, err
		}
		if pause == nil {
			pause = time.NewTimer(interval)
			defer pause.Stop()
		} else {
			pause.Reset(interval)
		}
		select {
		case <-watch.Done():
		case <-pause.C:
		}
	}
	return false, ctx.Err()
}

func checkWalletTx(ctx context.Context, c *provider.Client, hash string) (bool, error) {
	if c.KoiosURL != "" {
		const route = "tx_status"
		var raw json.RawMessage
		if err := c.Koios(ctx, route, map[string][]string{"_tx_hashes": {hash}}, &raw); err != nil {
			return false, walletKoiosError(route, err)
		}
		var rows []json.RawMessage
		if json.Unmarshal(raw, &rows) != nil || len(rows) == 0 {
			return false, nil
		}
		var entry struct {
			Hash          string  `json:"tx_hash"`
			Confirmations float64 `json:"num_confirmations"`
		}
		// A transaction can disappear from the index after a rollback.
		// Only the current reply can confirm it.
		if json.Unmarshal(rows[0], &entry) != nil || entry.Hash != "" && !strings.EqualFold(entry.Hash, hash) {
			return false, nil
		}
		return entry.Confirmations > 0, nil
	}
	hash = strings.ToLower(hash)
	outputs, err := c.ByRef(ctx, []string{hash + "#0"})
	if err != nil {
		return false, err
	}
	for _, u := range outputs {
		if u.Id.Index() == 0 && u.Id.Id().String() == hash {
			return true, nil
		}
	}
	return false, nil
}
