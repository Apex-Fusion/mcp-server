package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"math/bits"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

func explorerURL() string {
	explorer := os.Getenv("VECTOR_EXPLORER_URL")
	if explorer == "" {
		explorer = "https://vector.testnet.apexscan.org"
	}
	return explorer
}

func RegisterOps(tools map[string]server.Handler, c *provider.Client, _ *deployment.Deployment) {
	explorer := explorerURL()
	tools["vector_get_balance"] = boundWalletRead(getWalletBalance(c))
	tools["vector_get_transaction_history"] = boundWalletRead(getWalletHistory(c, explorer))
	tools["vector_dry_run"] = boundWalletRead(dryRunWallet(c))
	tools["vector_submit_transaction"] = submitWallet(c, explorer)
	tools["vector_await_transaction"] = awaitWallet(c, explorer)
}

func boundWalletRead(h server.Handler) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return h(ctx, raw)
	}
}

func validWalletHash(hash string) bool {
	var id common.Blake2b256
	return len(hash) == 64 && id.UnmarshalText([]byte(hash)) == nil
}

// walletAP3X takes decimal digits in lovelace. It never rounds through a float.
func walletAP3X(digits string) string {
	point := len(digits) - 6
	if point <= 0 {
		return "0." + "000000"[:-point] + digits
	}
	return digits[:point] + "." + digits[point:]
}

type balanceAsset struct {
	policy common.Blake2b224
	name   string
}

type balanceToken struct {
	balanceAsset
	quantity *big.Int
}

func getWalletBalance(c *provider.Client) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var p struct {
			Address string `json:"address"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return "", err
		}
		utxos, err := c.UTxOs(ctx, p.Address)
		if err != nil {
			return "Failed to retrieve Vector address balance: " + err.Error(), nil
		}
		var lovelace big.Int
		var amounts map[balanceAsset]*big.Int
		for _, u := range utxos {
			lovelace.Add(&lovelace, u.Output.Amount())
			assets := u.Output.Assets()
			if assets == nil {
				continue
			}
			for _, policy := range assets.Policies() {
				for _, name := range assets.Assets(policy) {
					key := balanceAsset{policy, string(name)}
					qty := assets.Asset(policy, name)
					if previous := amounts[key]; previous != nil {
						previous.Add(previous, qty)
						continue
					}
					if amounts == nil {
						amounts = make(map[balanceAsset]*big.Int)
					}
					amounts[key] = new(big.Int).Set(qty)
				}
			}
		}
		var text strings.Builder
		fmt.Fprintf(&text, "Vector Address Balance for %s:\n\nAP3X Balance: %s AP3X\nUTxO Count: %d\n\n", p.Address, walletAP3X(lovelace.String()), len(utxos))
		if len(amounts) == 0 {
			text.WriteString("No token holdings found")
			return text.String(), nil
		}
		tokens := make([]balanceToken, 0, len(amounts))
		for asset, n := range amounts {
			tokens = append(tokens, balanceToken{asset, n})
		}
		slices.SortFunc(tokens, func(a, b balanceToken) int {
			if cmp := b.quantity.Cmp(a.quantity); cmp != 0 {
				return cmp
			}
			if cmp := bytes.Compare(a.policy[:], b.policy[:]); cmp != 0 {
				return cmp
			}
			return strings.Compare(a.name, b.name)
		})
		fmt.Fprintf(&text, "Token Holdings (%d):", len(tokens))
		for _, token := range tokens {
			policy := token.policy.String()
			name := displayWalletAsset(token.name)
			if name == "" {
				name = policy
			}
			fmt.Fprintf(&text, "\n%s %s (Policy: %s...)", token.quantity, name, policy[:8])
		}
		return text.String(), nil
	}
}

func dryRunWallet(c *provider.Client) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var p struct {
			CBOR          string        `json:"txCbor"`
			Outputs       []buildOutput `json:"outputs"`
			ChangeAddress string        `json:"changeAddress"`
			Metadata      string        `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			observe.Refuse(ctx)
			return "", err
		}
		fail := func(reason string) (string, error) {
			observe.Refuse(ctx)
			return "Dry run failed: " + reason, nil
		}
		builtHere := false
		if p.CBOR == "" && len(p.Outputs) > 0 {
			if p.ChangeAddress == "" {
				return fail("changeAddress is required when building from outputs")
			}
			chain, err := openBuildWallet(ctx, c, p.ChangeAddress)
			if err != nil {
				return fail(err.Error())
			}
			built, err := buildMultiOutput(chain, p.Outputs, p.Metadata)
			if err != nil {
				return fail(err.Error())
			}
			p.CBOR, builtHere = built.CBOR, true
		}
		if p.CBOR == "" {
			return fail("Provide either txCbor or outputs to evaluate")
		}
		fee, err := walletTransactionFee(p.CBOR)
		if err != nil {
			return fail(err.Error())
		}

		memory, cpu, err := evaluateWalletCBOR(ctx, c, p.CBOR)
		if err != nil {
			observe.Refuse(ctx)
		}
		valid, units, note := "Yes", "", ""
		switch {
		case err != nil && builtHere:
			note = "\nNote: Script evaluation unavailable: " + err.Error() + ". Fee estimate is from transaction building."
		case err != nil:
			valid = "No"
			note = "\nNote: Evaluation failed: " + err.Error()
		case memory > 0 || cpu > 0:
			units = fmt.Sprintf("Execution Units: Memory %d, CPU %d", memory, cpu)
		}
		digits := strconv.FormatUint(fee, 10)
		return fmt.Sprintf("# Dry Run Result\n\nValid: %s\nEstimated Fee: %s AP3X (%s lovelace)\n%s\n%s\n\nNo transaction was submitted to the network.",
			valid, walletAP3X(digits), digits, units, note), nil
	}
}

func evaluateWalletCBOR(ctx context.Context, c *provider.Client, tx string) (memory, cpu uint64, err error) {
	params := map[string]map[string]string{"transaction": {"cbor": tx}}
	var rows []struct {
		Budget struct {
			Memory uint64 `json:"memory"`
			CPU    uint64 `json:"cpu"`
		} `json:"budget"`
	}
	if err := c.RPC(ctx, "evaluateTransaction", params, &rows); err != nil {
		return 0, 0, err
	}
	for _, row := range rows {
		var overflowMemory, overflowCPU uint64
		memory, overflowMemory = bits.Add64(memory, row.Budget.Memory, 0)
		cpu, overflowCPU = bits.Add64(cpu, row.Budget.CPU, 0)
		if overflowMemory|overflowCPU != 0 {
			observe.Fail(ctx)
			return 0, 0, errors.New("Ogmios request failed (evaluateTransaction): invalid validator budget")
		}
	}
	return memory, cpu, nil
}
