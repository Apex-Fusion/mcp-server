package vault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/blinklabs-io/plutigo/data"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

// EscrowVaultResult identifies the spending input or explains why Koios does
// not show a payment by the delegation. It does not attest to confirmations.
type EscrowVaultResult struct {
	Paid       bool   `json:"paid"`
	VaultRef   string `json:"vaultRef,omitempty"`
	EscrowRef  string `json:"escrowRef,omitempty"`
	Delegation string `json:"delegation,omitempty"`
	PayTx      string `json:"payTx,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

type txIO struct {
	koiosRef
	Payment struct {
		Credential string `json:"cred"`
	} `json:"payment_addr"`
	Inline struct {
		Value json.RawMessage `json:"value"`
	} `json:"inline_datum"`
}

type scriptRun struct {
	Hash   string          `json:"script_hash"`
	Spends *koiosRef       `json:"spends_input"`
	Valid  json.RawMessage `json:"valid_contract"`
	Input  struct {
		Redeemer struct {
			Purpose string `json:"purpose"`
			Datum   struct {
				Value json.RawMessage `json:"value"`
			} `json:"datum"`
		} `json:"redeemer"`
	} `json:"input"`
}

func (s scriptRun) isPay(hash string) bool {
	r := s.Input.Redeemer
	if !strings.EqualFold(s.Hash, hash) || r.Purpose != "spend" {
		return false
	}
	d, err := koiosDatum(r.Datum.Value, 0)
	if err != nil {
		return false
	}
	_, err = p.Fields(d, 0, 0)
	return err == nil
}

type koiosTx struct {
	Hash      string          `json:"tx_hash"`
	Inputs    json.RawMessage `json:"inputs"`
	Outputs   json.RawMessage `json:"outputs"`
	Contracts json.RawMessage `json:"plutus_contracts"`
	Valid     json.RawMessage `json:"valid_contract"`
}

// EscrowPaidFromVault reads the transaction that made an escrow. Only a Pay
// run of the vault script with explicit successful validation is evidence.
// A vault Close alongside an escrow, or a continuation, is not a payment.
func EscrowPaidFromVault(ctx context.Context, c *provider.Client, d *deployment.Deployment, escrowRef, delegationID string) (EscrowVaultResult, error) {
	hash, index, err := parseRef(escrowRef)
	if err != nil {
		return EscrowVaultResult{}, err
	}
	id := strings.ToLower(delegationID)
	if !isHex(id, 32) {
		return EscrowVaultResult{}, errors.New("The delegation must be 64 hex characters.")
	}
	if d == nil {
		return EscrowVaultResult{}, errors.New(deployment.NotConfigured)
	}
	body := map[string]any{
		"_tx_hashes": []string{hash}, "_inputs": true, "_scripts": true, "_assets": false,
		"_metadata": false, "_certs": false, "_withdrawals": false, "_bytecode": false,
	}
	rows, err := koiosRows(ctx, c, "tx_info", body)
	if err != nil {
		return EscrowVaultResult{}, err
	}
	for _, raw := range rows {
		var tx koiosTx
		if json.Unmarshal(raw, &tx) == nil && strings.EqualFold(tx.Hash, hash) {
			return provePayment(tx, d, hash, index, id)
		}
	}
	return EscrowVaultResult{
		Reason: "transaction_not_found",
		Detail: fmt.Sprintf("Koios does not know the transaction %s: it does not exist, or it is not indexed yet", hash),
	}, nil
}

func provePayment(tx koiosTx, d *deployment.Deployment, hash string, index uint32, id string) (EscrowVaultResult, error) {
	ref := formatRef(hash, index)
	not := func(reason, message string, args ...any) (EscrowVaultResult, error) {
		return EscrowVaultResult{Reason: reason, Detail: fmt.Sprintf(message, args...)}, nil
	}
	if string(tx.Valid) == "false" {
		return not("contract_failed", "the transaction %s failed script validation: it took the collateral and made no output, so %s does not exist", hash, ref)
	}
	var contracts []json.RawMessage
	_ = json.Unmarshal(tx.Contracts, &contracts)
	var payRuns []scriptRun
	for _, raw := range contracts {
		var run scriptRun
		if json.Unmarshal(raw, &run) != nil || !run.isPay(d.VaultHash) {
			continue
		}
		if string(run.Valid) == "false" {
			return not("contract_failed", "the transaction %s failed script validation (its Pay run of the vault script has valid_contract false): it took the collateral and made no output, so %s does not exist", hash, ref)
		}
		payRuns = append(payRuns, run)
	}
	for _, run := range payRuns {
		if string(run.Valid) != "true" {
			return EscrowVaultResult{}, errors.New("Koios tx_info: a Pay run of the vault script has no valid_contract that is true or false: the answer is incomplete")
		}
	}
	var inputs []json.RawMessage
	if json.Unmarshal(tx.Inputs, &inputs) != nil || len(inputs) == 0 {
		return EscrowVaultResult{}, errors.New("Koios tx_info: response has no inputs")
	}
	var outputs []json.RawMessage
	_ = json.Unmarshal(tx.Outputs, &outputs)
	if !slices.ContainsFunc(outputs, func(raw json.RawMessage) bool {
		var o txIO
		return json.Unmarshal(raw, &o) == nil && o.Index != nil && *o.Index == index && strings.EqualFold(o.Payment.Credential, d.EscrowHash)
	}) {
		return not("not_an_escrow_output", "output %s is not an output at the escrow script %s", ref, d.EscrowHash)
	}
	var earlier, vaultRefs []string
	var vaultInputs []txIO
	for _, raw := range inputs {
		var input txIO
		if json.Unmarshal(raw, &input) != nil {
			continue
		}
		switch strings.ToLower(input.Payment.Credential) {
		case d.EscrowHash:
			if input.ref() == "" {
				return EscrowVaultResult{}, errors.New("Koios tx_info: an escrow input has no valid reference")
			}
			earlier = append(earlier, input.ref())
		case d.VaultHash:
			if input.ref() == "" {
				return EscrowVaultResult{}, errors.New("Koios tx_info: a vault input has no valid reference")
			}
			vaultInputs = append(vaultInputs, input)
			vaultRefs = append(vaultRefs, input.ref())
		}
	}
	if len(earlier) != 0 {
		return not("continuation", "the transaction spent the escrow output %s, so %s is a later state of an escrow (a claim, a submit or an accept): give the first output of the escrow", strings.Join(earlier, ", "), ref)
	}
	if len(vaultInputs) == 0 {
		return not("no_vault_input", "no input of the transaction %s is at the vault script %s", hash, d.VaultHash)
	}
	if len(contracts) == 0 {
		return EscrowVaultResult{}, errors.New("Koios tx_info: response has no script list")
	}
	var paid, named []string
	var match string
	for i, input := range vaultInputs {
		in := vaultRefs[i]
		if !slices.ContainsFunc(payRuns, func(run scriptRun) bool {
			if run.Spends != nil {
				return run.Spends.ref() == in
			}
			return len(vaultInputs) == 1
		}) {
			continue
		}
		paid = append(paid, in)
		value, err := koiosDatum(input.Inline.Value, 0)
		if err != nil {
			return not("unreadable_vault_datum", "the datum of the vault output %s cannot be read (%s)", in, err)
		}
		v, err := datumOf(value)
		if err != nil {
			return not("unreadable_vault_datum", "the datum of the vault output %s cannot be read (%s)", in, err)
		}
		if v.kind == returnedKind {
			named = append(named, "no delegation (Returned)")
		} else {
			named = append(named, "the delegation "+v.delegation)
			if v.delegation == id && match == "" {
				match = in
			}
		}
	}
	if len(paid) == 0 {
		return not("not_a_payment", "the vault output %s was not spent with the Pay redeemer, so the vault did not pay this escrow", strings.Join(vaultRefs, ", "))
	}
	if match == "" {
		return not("other_delegation", "the vault output %s that paid names %s, not the delegation %s", strings.Join(paid, ", "), strings.Join(named, ", "), id)
	}
	return EscrowVaultResult{Paid: true, VaultRef: match, EscrowRef: ref, Delegation: id, PayTx: hash}, nil
}

// Koios' tx_info input datums use the Plutus JSON form. Vault datums and
// redeemers contain only constructors, integers and byte strings. Koios
// accepts either a decimal string or a JSON number for the integer fields.
func koiosDatum(raw json.RawMessage, depth int) (p.Data, error) {
	if depth > 4 {
		return nil, errors.New("the vault datum is nested too deeply")
	}
	var v struct {
		Int         json.RawMessage   `json:"int"`
		Bytes       json.RawMessage   `json:"bytes"`
		Constructor json.RawMessage   `json:"constructor"`
		Fields      []json.RawMessage `json:"fields"`
	}
	if json.Unmarshal(raw, &v) != nil {
		return nil, errors.New("not a Plutus Data value")
	}
	switch {
	case v.Int != nil:
		n, ok := koiosInteger(v.Int)
		if !ok {
			return nil, errors.New("an int is not a number")
		}
		return data.NewInteger(n), nil
	case v.Bytes != nil:
		var value *string
		if json.Unmarshal(v.Bytes, &value) == nil && value != nil {
			if b := p.Bytes(*value); b != nil {
				return b, nil
			}
		}
		return nil, errors.New("bytes are not hex")
	case v.Constructor != nil && v.Fields != nil && len(v.Fields) <= 4:
		n, ok := koiosInteger(v.Constructor)
		if !ok || !n.IsUint64() || n.Uint64() > 1 {
			return nil, errors.New("not a vault constructor")
		}
		fields := make([]p.Data, len(v.Fields))
		for i, raw := range v.Fields {
			x, err := koiosDatum(raw, depth+1)
			if err != nil {
				return nil, err
			}
			fields[i] = x
		}
		return p.Constr(uint(n.Uint64()), fields...), nil
	default:
		return nil, errors.New("not a Plutus Data value")
	}
}

func koiosInteger(raw json.RawMessage) (*big.Int, bool) {
	value := string(raw)
	if len(raw) != 0 && raw[0] == '"' {
		if json.Unmarshal(raw, &value) != nil {
			return nil, false
		}
		value = strings.TrimSpace(value)
	}
	return new(big.Int).SetString(value, 10)
}
