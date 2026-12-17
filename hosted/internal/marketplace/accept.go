package marketplace

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const (
	minPayment   = 1_000_000
	minFee       = 500_000
	acceptWindow = 600_000
	signCopy     = "Sign it locally with vector_signer_sign { txCbor }, broadcast with vector_submit_transaction { signedTxCbor }, then confirm with vector_await_transaction { txHash }."
)

type acceptArgs struct {
	Change string `json:"changeAddress"`
	Ref    string `json:"escrow_ref"`
}

func Accept(c *provider.Client, d *deployment.Deployment) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var p acceptArgs
		if err := json.Unmarshal(raw, &p); err != nil {
			return "", err
		}
		text, err := buildAccept(ctx, c, d, p, time.Now().UnixMilli())
		if err != nil {
			return render.Failure("build accept", err,
				"The escrow must be in Submitted state; the refusal above names the state when one was found. If a receipt has arrived, verify it first with vector_marketplace_verify_receipt",
				"Accept must land within 600 s of Submit; after that the supplier may Release and keep everything locked (price + both bonds + any floor excess)",
				"The wallet needs one pure 5-unit output as collateral"), nil
		}
		return text, nil
	}
}

func validateAccept(e Escrow, buyer string, now int64) error {
	refuse := func(reason, rule string) error {
		return fmt.Errorf("%s The escrow contract refuses the same transaction on chain (Accept: %s). (escrow %s)", reason, rule, e.Ref)
	}
	if e.Buyer != buyer {
		return refuse("This escrow was posted by another key; you are not the buyer.", "the buyer key signs")
	}
	if e.State != "Submitted" || !e.HasSubmittedAt {
		return refuse("Escrow state is "+e.State+"; Accept needs Submitted.", "the state is Submitted")
	}
	if e.SubmittedAt > math.MaxInt64-acceptWindow || e.SupplierBond < 0 || e.BuyerBond < 0 || e.Price < 0 || e.Price > math.MaxInt64-e.SupplierBond {
		return errors.New("Invalid escrow amounts or submission time.")
	}
	if until := e.SubmittedAt + acceptWindow; now > until {
		closed := time.UnixMilli(until).UTC().Format("2006-01-02T15:04:05.000Z")
		return refuse("Accept window closed at "+closed+"; the supplier may now Release.", "the validity range ends at most 600 s after the Submit")
	}
	return nil
}

func buildAccept(ctx context.Context, c *provider.Client, d *deployment.Deployment, p acceptArgs, now int64) (string, error) {
	chain, err := ledger.Open(ctx, c, p.Change)
	if err != nil {
		return "", err
	}
	buyer, err := chain.WalletKey()
	if err != nil {
		return "", err
	}
	e, err := Resolve(ctx, c, d, p.Ref)
	if err != nil {
		return "", err
	}
	if err := validateAccept(e, buyer.String(), now); err != nil {
		return "", err
	}
	if err := chain.CheckCollateral(); err != nil {
		return "", err
	}
	ref, err := Reference(ctx, c, d, e.Identity)
	if err != nil {
		return "", err
	}
	chain.Refs = []common.Utxo{ref}
	chain.UseNodeEvaluation = !e.Identity
	tx, err := chain.NewTx()
	if err != nil {
		return "", err
	}
	until := e.SubmittedAt + acceptWindow
	from := now - 60_000
	if e.Identity {
		from = max(from, until-3_600_000)
	}
	if err := chain.Window(tx, from, until); err != nil {
		return "", err
	}
	pkh, err := hex.DecodeString(e.Supplier)
	if err != nil {
		return "", err
	}
	supplier, err := common.NewAddressFromParts(common.AddressTypeKeyNone, common.AddressNetworkMainnet, pkh, nil)
	if err != nil {
		return "", err
	}
	refund := &apollo.Payment{Receiver: chain.Address, Lovelace: max(int64(minPayment), e.BuyerBond)}
	if e.RefundAddress != "" {
		refund.Receiver, err = common.NewAddress(e.RefundAddress)
		if err != nil {
			return "", err
		}
		if len(e.RefundDatum) > 0 {
			refund.IsInline = true
			refund.Datum = new(common.Datum)
			if err := refund.Datum.UnmarshalCBOR(e.RefundDatum); err != nil {
				return "", err
			}
			if err := refund.EnsureMinUTXO(chain); err != nil {
				return "", err
			}
		}
	}
	var redeemer common.Datum
	// Escrow.Accept is the nullary constructor at index 2.
	if err := redeemer.UnmarshalCBOR([]byte{0xd8, 0x7b, 0x80}); err != nil {
		return "", err
	}
	amount := max(int64(minPayment), e.Price+e.SupplierBond)
	tx.Spend(e.Live, redeemer)
	tx.PayToAddress(supplier, amount).AddPayment(refund).AddRequiredSigner(buyer)
	built, err := ledger.Finish(tx, minFee)
	if err != nil {
		return "", err
	}
	return acceptText(e, built, p.Change, amount, refund.Receiver.String(), refund.Lovelace, (until-now)/1000)
}

func raised(yes bool) string {
	if yes {
		return " (raised to the 1-unit minimum)"
	}
	return ""
}

type signer struct {
	Hash  string   `json:"key_hash"`
	Roles []string `json:"roles"`
}

func acceptText(e Escrow, tx ledger.Build, change string, amount int64, to string, back, seconds int64) (string, error) {
	var did *string
	layout, agent, bondTo, warn := "legacy", "", "", ""
	if e.Identity {
		s := "did:vector:" + e.AgentID
		did = &s
		layout = "identity"
		agent = "**Agent:** " + s + " (the escrow names it; its receipt must name it too)\n"
	}
	if to != change {
		bondTo = " to the escrow's refund address " + to
	}
	if seconds < 120 {
		warn = fmt.Sprintf("\n\n**Hurry:** only %d s remain in the accept window.", seconds)
	}
	md := fmt.Sprintf("# Unsigned Accept Built (Not Submitted)\n\n**Escrow:** `%s`\n%s"+
		"**Supplier receives:** %s%s at supplier key `%s`\n**Your bond back:** %s%s%s\n"+
		"**Estimated fee:** %s\n**Required signers:** `%s` (buyer; wallet (inputs, fee and collateral))%s\n\n"+
		"**Unsigned TX CBOR:**\n```\n%s\n```\n\n%s", e.Ref, agent, render.Units(amount), raised(amount > e.Price+e.SupplierBond), e.Supplier,
		render.Units(back), raised(back > e.BuyerBond), bondTo, render.Units(tx.Fee), e.Buyer, warn, tx.CBOR, signCopy)
	return render.WithJSON(md, struct {
		Ref      string   `json:"escrow_ref"`
		Layout   string   `json:"layout"`
		Agent    *string  `json:"agent_did"`
		Hash     string   `json:"tx_hash"`
		Signers  []signer `json:"required_signers"`
		Supplier string   `json:"supplier_pkh"`
		Paid     string   `json:"supplier_lovelace"`
		Back     string   `json:"buyer_lovelace"`
		Address  string   `json:"buyer_address"`
		Left     int64    `json:"seconds_left"`
	}{e.Ref, layout, did, tx.Hash, []signer{{e.Buyer, []string{"buyer", "wallet (inputs, fee and collateral)"}}}, e.Supplier, strconv.FormatInt(amount, 10), strconv.FormatInt(back, 10), to, seconds})
}
