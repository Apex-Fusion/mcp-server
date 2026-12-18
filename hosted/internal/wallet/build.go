package wallet

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const defaultOutputLovelace = 2_000_000

// RegisterBuilds adds the six address-only transaction builders.
func RegisterBuilds(tools map[string]server.Handler, c *provider.Client, _ *deployment.Deployment) {
	tools["vector_build_send_apex"] = walletBuilder(c, sendApex, "build transaction",
		"Verify the change address is your funded wallet address (addr1...)",
		"Verify the recipient address is correct (addr1...)",
		"Ensure the wallet has enough AP3X for the amount plus fees")
	tools["vector_build_send_tokens"] = walletBuilder(c, sendTokens, "build token transaction",
		"Check that the wallet at changeAddress holds the token and enough AP3X",
		"Verify the policy ID (56 hex chars) and asset name are correct",
		"Verify the recipient address is correct (addr1...)")
	tools["vector_build_transaction"] = walletBuilder(c, sendOutputs, "build transaction",
		"Verify all recipient addresses are valid (addr1...)",
		"Ensure the wallet at changeAddress has enough AP3X for outputs + fees")
	tools["vector_build_deploy_contract"] = walletBuilder(c, deployContract, "build contract deployment",
		"Verify the script CBOR is valid hex (compiled Aiken or Plutus output)",
		"Ensure the wallet at changeAddress has sufficient AP3X for the locked amount + fees",
		"Check that the script type matches the compiled version (PlutusV1/V2/V3)")
	tools["vector_build_interact_contract"] = walletBuilder(c, interactContract, "build contract interaction",
		"For 'spend': ensure the script address has UTxOs and the redeemer satisfies the validator",
		"For 'lock': ensure the wallet at changeAddress has sufficient AP3X and the datum matches the script's expectations",
		"Spending requires collateral - ensure the wallet has a pure-AP3X UTxO (no native tokens)",
		"Verify the script CBOR matches the deployed script exactly")
	tools["vector_build_deregister_agent"] = walletBuilder(c, deregisterAgent, "build agent deregistration",
		"Verify the agent DID is correct",
		"The changeAddress must be the agent's current owner wallet",
		"Use vector_get_agent_profile to check the agent's current state",
		"If the error mentions needing a plain AP3X-only UTxO: the wallet must hold at least one token-free UTxO; send yourself a small AP3X transfer first.")
}

type buildWallet struct {
	ChangeAddress string `json:"changeAddress"`
}

func (w buildWallet) address() string { return w.ChangeAddress }

func walletBuilder[P interface{ address() string }](c *provider.Client, build func(context.Context, *ledger.Chain, P) (string, error), action string, tips ...string) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var p P
		if err := json.Unmarshal(raw, &p); err != nil {
			return "", err
		}
		chain, err := openBuildWallet(ctx, c, p.address())
		if err == nil {
			var text string
			text, err = build(ctx, chain, p)
			if err == nil {
				return text, nil
			}
		}
		return render.Failure(action, err, tips...), nil
	}
}

// Lucid accepts the raw hex form as well as a Shelley or Byron text address.
func openBuildWallet(ctx context.Context, c *provider.Client, text string) (*ledger.Chain, error) {
	if len(text) <= 1024 && isWalletHex(text) {
		addr, err := walletAddress(text, "change")
		if err != nil {
			return nil, err
		}
		text = addr.String()
	}
	chain, err := ledger.Open(ctx, c, text)
	if err == nil && chain.Address.NetworkId() != common.AddressNetworkMainnet {
		return nil, errors.New("Invalid change address: Address is not on the mainnet network.")
	}
	return chain, err
}

func walletAddress(text, role string) (common.Address, error) {
	if len(text) > 1024 {
		if n := utf16Length(text); n > 1024 {
			return common.Address{}, fmt.Errorf("Invalid %s address: The text has %d characters, and an address has at most 1024. It starts with: %.40s", role, n, text)
		}
	}
	var addr common.Address
	var err error
	if isWalletHex(text) && len(text)%2 == 0 {
		raw, _ := hex.DecodeString(text)
		addr, err = common.NewAddressFromBytes(raw)
	} else {
		addr, err = common.NewAddress(text)
	}
	if err != nil || common.CheckAddressFullyConsumed(addr) != nil || common.CheckAddressPointerInRange(addr) != nil {
		return common.Address{}, fmt.Errorf("Invalid %s address: No address type matched for: %s", role, text)
	}
	if addr.Type() == common.AddressTypeNoneKey || addr.Type() == common.AddressTypeNoneScript {
		return common.Address{}, fmt.Errorf("Invalid %s address: Address must have a payment credential.", role)
	}
	if addr.NetworkId() != common.AddressNetworkMainnet {
		return common.Address{}, fmt.Errorf("Invalid %s address: Address is not on the mainnet network.", role)
	}
	return addr, nil
}

func isWalletHex(text string) bool {
	if text == "" {
		return false
	}
	for i := range len(text) {
		b := text[i]
		if (b < '0' || b > '9') && (b|32 < 'a' || b|32 > 'f') {
			return false
		}
	}
	return true
}

// Match Buffer.toString('utf8') for binary asset names. Consume the valid
// prefix of each incomplete rune before writing its replacement character.
func displayWalletAsset(text string) string {
	if utf8.ValidString(text) {
		return text
	}
	var out strings.Builder
	for len(text) > 0 {
		r, n := utf8.DecodeRuneInString(text)
		if r == utf8.RuneError && n == 1 {
			for n < len(text) && !utf8.FullRuneInString(text[:n+1]) {
				n++
			}
		}
		out.WriteRune(r)
		text = text[n:]
	}
	return out.String()
}

type apexBuildInput struct {
	buildWallet
	Recipient string  `json:"recipientAddress"`
	Amount    float64 `json:"amount"`
	Metadata  string  `json:"metadata"`
}

func sendApex(_ context.Context, chain *ledger.Chain, p apexBuildInput) (string, error) {
	addr, err := walletAddress(p.Recipient, "recipient")
	if err != nil {
		return "", err
	}
	if p.Amount <= 0 {
		return "", errors.New("Amount must be a positive number")
	}
	coins, err := apexLovelace(p.Amount)
	if err != nil {
		return "", err
	}
	tx, err := chain.NewTx()
	if err != nil {
		return "", err
	}
	if err := addWalletOutput(tx, addr, coins, nil, nil); err != nil {
		return "", err
	}
	if err := attachWalletMetadata(tx, p.Metadata); err != nil {
		return "", err
	}
	b, err := ledger.Finish(tx, 0)
	if err != nil {
		return "", err
	}
	amount := strings.TrimRight(walletAP3X(strconv.FormatUint(b.Outputs[0].OutputAmount.Amount, 10)), "0")
	head := fmt.Sprintf("# Unsigned Transaction Built\n\n**Amount:** %s AP3X\n**To:** %s\n**Estimated Fee:** %s AP3X\n**Tx Hash:** %s", strings.TrimSuffix(amount, "."), p.Recipient, render.Units(b.Fee), b.Hash)
	return walletBuildText(head, b, chain, false,
		"Non-custodial flow: 1) sign locally with vector_signer_sign { txCbor } - your keys never leave your machine; 2) broadcast with vector_submit_transaction { signedTxCbor }; 3) confirm with vector_await_transaction { txHash }.", walletBuildDetails{})
}

type tokenBuildInput struct {
	buildWallet
	Recipient string  `json:"recipientAddress"`
	Policy    string  `json:"policyId"`
	Asset     string  `json:"assetName"`
	Amount    string  `json:"amount"`
	ADA       float64 `json:"adaAmount"`
}

func sendTokens(_ context.Context, chain *ledger.Chain, p tokenBuildInput) (string, error) {
	addr, err := walletAddress(p.Recipient, "recipient")
	if err != nil {
		return "", err
	}
	if len(p.Policy) != 56 || !isWalletHex(p.Policy) {
		return "", errors.New("Invalid policy id: expected 56 hex characters")
	}
	name, display := p.Asset, p.Asset
	if name == "" {
		display = p.Policy[:8] + "..."
	} else if isWalletHex(name) {
		if len(name) > 64 || len(name)%2 != 0 {
			return "", errors.New("Invalid asset name: expected up to 32 bytes of hex")
		}
		raw, _ := hex.DecodeString(name)
		display = displayWalletAsset(string(raw))
	} else {
		if len(name) > 32 {
			return "", errors.New("Invalid asset name: expected up to 32 bytes of text")
		}
		name = hex.EncodeToString([]byte(name))
	}
	coins := uint64(defaultOutputLovelace)
	if p.ADA != 0 {
		coins, err = apexLovelace(p.ADA)
		if err != nil {
			return "", err
		}
	}
	qty := ledger.Trim(p.Amount)
	if qty == "" || strings.HasPrefix(qty, "-") {
		return "", errors.New("Amount must be a positive number")
	}
	n, err := walletQuantity(qty)
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", errors.New("Amount must be a positive number")
	}
	var assets walletAssets
	if err := assets.add(p.Policy+name, n); err != nil {
		return "", err
	}
	tx, err := chain.NewTx()
	if err != nil {
		return "", err
	}
	if err := addWalletOutput(tx, addr, coins, assets, nil); err != nil {
		return "", err
	}
	b, err := ledger.Finish(tx, 0)
	if err != nil {
		return "", err
	}
	var lifted string
	if sent := b.Outputs[0].OutputAmount.Amount; sent > coins {
		lifted = "\n**AP3X with tokens:** " + walletAP3X(strconv.FormatUint(sent, 10)) + " AP3X"
	}
	head := fmt.Sprintf("# Unsigned Token Transaction Built\n\n**Token:** %s\n**Amount:** %s\n**To:** %s%s\n**Estimated Fee:** %s AP3X\n**Tx Hash:** %s", display, p.Amount, p.Recipient, lifted, render.Units(b.Fee), b.Hash)
	return walletBuildText(head, b, chain, false,
		"Non-custodial flow: 1) sign locally with vector_signer_sign { txCbor }; 2) broadcast with vector_submit_transaction { signedTxCbor }; 3) confirm with vector_await_transaction { txHash }.", walletBuildDetails{})
}

type buildOutput struct {
	Address  string            `json:"address"`
	Lovelace float64           `json:"lovelace"`
	Assets   map[string]string `json:"assets"`
}

type multiBuildInput struct {
	buildWallet
	Outputs  []buildOutput `json:"outputs"`
	Metadata string        `json:"metadata"`
}

func buildMultiOutput(chain *ledger.Chain, outputs []buildOutput, metadata string) (ledger.Build, error) {
	if len(outputs) == 0 {
		return ledger.Build{}, errors.New("At least one output is required")
	}
	tx, err := chain.NewTx()
	if err != nil {
		return ledger.Build{}, err
	}
	for _, o := range outputs {
		addr, err := walletAddress(o.Address, "recipient")
		if err != nil {
			return ledger.Build{}, err
		}
		coins, assets, err := walletOutputAmount(o.Lovelace, o.Assets)
		if err != nil {
			return ledger.Build{}, err
		}
		if err := addWalletOutput(tx, addr, coins, assets, nil); err != nil {
			return ledger.Build{}, err
		}
	}
	if err := attachWalletMetadata(tx, metadata); err != nil {
		return ledger.Build{}, err
	}
	return ledger.Finish(tx, 0)
}

func sendOutputs(_ context.Context, chain *ledger.Chain, p multiBuildInput) (string, error) {
	b, err := buildMultiOutput(chain, p.Outputs, p.Metadata)
	if err != nil {
		return "", err
	}
	// The builder emits payments in request order, then appends change.
	var total uint64
	for i := range p.Outputs {
		total += b.Outputs[i].OutputAmount.Amount
	}
	head := fmt.Sprintf("# Unsigned Transaction Built (Not Submitted)\n\n**Tx Hash:** %s\n**Fee:** %s AP3X\n**Outputs:** %d\n**Total AP3X:** %s AP3X", b.Hash, render.Units(b.Fee), len(p.Outputs), walletAP3X(strconv.FormatUint(total, 10)))
	return walletBuildText(head, b, chain, false,
		"Use vector_dry_run with this CBOR to simulate it, sign it locally with vector_signer_sign, broadcast with vector_submit_transaction, then confirm with vector_await_transaction { txHash }.", walletBuildDetails{})
}

type walletBuildDetails struct {
	Action        string         `json:"action,omitempty"`
	ScriptAddress string         `json:"script_address,omitempty"`
	ScriptHash    string         `json:"script_hash,omitempty"`
	ScriptType    string         `json:"script_type,omitempty"`
	Hash          string         `json:"tx_hash"`
	Fee           string         `json:"fee"`
	Signers       ledger.Signers `json:"required_signers"`
}

func walletBuildText(head string, b ledger.Build, chain *ledger.Chain, spend bool, flow string, details walletBuildDetails) (string, error) {
	key, err := chain.WalletKey()
	if err != nil {
		return "", err
	}
	role := "wallet (inputs and fee)"
	if spend {
		role = ledger.WalletRole
	}
	hash := key.String()
	details.Signers.Add(hash, role)
	if spend {
		details.Signers.Add(hash, "named in the transaction as a required signer")
	}
	details.Hash, details.Fee = b.Hash, strconv.FormatInt(b.Fee, 10)
	md := fmt.Sprintf("%s\n**Required signers:** `%s` (%s)\n\n**Unsigned TX CBOR:**\n```\n%s\n```\n\n%s",
		head, hash, strings.Join(details.Signers[0].Roles, "; "), b.CBOR, flow)
	return render.WithJSON(md, details)
}

// walletNumber uses the shortest decimal representation of a JSON number.
// JSON.stringify and Number.toString use the same exponent cutoffs.
func walletNumber(n float64) string {
	if n == 0 {
		return "0"
	}
	if math.IsInf(n, 1) {
		return "Infinity"
	}
	if math.IsInf(n, -1) {
		return "-Infinity"
	}
	if a := math.Abs(n); a >= 1e-6 && a < 1e21 {
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	return strings.Replace(strconv.FormatFloat(n, 'e', -1, 64), "e-0", "e-", 1)
}

func apexLovelace(amount float64) (uint64, error) {
	text := walletNumber(amount)
	if amount < 0 {
		return 0, fmt.Errorf("Amount must not be negative, got %s", text)
	}
	if strings.ContainsAny(text, "eE") {
		return 0, fmt.Errorf("Amount is out of range: %s", text)
	}
	whole, frac, _ := strings.Cut(text, ".")
	if len(frac) > 6 {
		return 0, fmt.Errorf("Amount has more than 6 decimal places (%s); AP3X is divisible to 6 places (1 lovelace).", text)
	}
	n, err := strconv.ParseUint(whole, 10, 64)
	var places uint64
	for i := range 6 {
		places *= 10
		if i < len(frac) {
			places += uint64(frac[i] - '0')
		}
	}
	if err != nil || n > (math.MaxUint64-places)/1_000_000 {
		return 0, fmt.Errorf("Amount is out of range: %s", text)
	}
	return n*1_000_000 + places, nil
}

func utf16Length(s string) int {
	n := 0
	for _, r := range s {
		n++
		if r > 0xffff {
			n++
		}
	}
	return n
}
