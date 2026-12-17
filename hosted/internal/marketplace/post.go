package marketplace

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"time"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const (
	postEscrowSwitchSlot    = 37_226_741
	EscrowSwitchName        = "the escrow switch (slot 37226741, 2026-11-03T13:25:41Z)"
	postLegacyEscrowAddress = "addr1wxqsaczee4upnn50n9dwgw9mkph77yqp0d9p0y5ul9c6jysrv9dl5"
	postCollateralMin       = 5_000_000
)

func LegacyEscrowRefusal(ref string) string {
	return "Advert " + ref + " has the legacy layout (it names no agent DID). From " + EscrowSwitchName + " on, new escrows go to identity-layout adverts only, so no new escrow is built for it. Hire an advert that names an agent (vector_marketplace_list_suppliers shows its DID) with vector_build_marketplace_post_escrow, or ask the supplier to post one with vector_build_marketplace_advert_post. Escrows posted before the switch keep their Accept, Reclaim and Release. The builder refuses this; no contract rule is involved."
}

var postSafeTipFailure = regexp.MustCompile(`^Ogmios request failed \([\w/]+\): (?:network error|invalid response|the node gave no list|-?\d+|error)`)

// AssertBeforeSwitch fails closed when the node cannot give a usable tip.
func AssertBeforeSwitch(ctx context.Context, c *provider.Client, refusal string) error {
	slot, err := c.Tip(ctx)
	if errors.Is(err, provider.ErrInvalidTip) {
		return fmt.Errorf("The node did not report a usable chain tip, so it is not known whether %s has passed.", EscrowSwitchName)
	}
	if err != nil {
		reason := postSafeTipFailure.FindString(err.Error())
		if reason == "" {
			reason = "node request failed (network error or timeout)"
		}
		return fmt.Errorf("Could not read the chain tip from the node, so it is not known whether %s has passed: %s", EscrowSwitchName, reason)
	}
	if slot >= postEscrowSwitchSlot {
		return errors.New(refusal)
	}
	return nil
}

// reserveMarketplaceCollateral excludes the smallest pure output of at
// least five units, if the rest can cover the lock, minimum fee and change.
func reserveMarketplaceCollateral(wallet []common.Utxo, lock int64) []common.Utxo {
	best, smallest := -1, uint64(0)
	for i, u := range wallet {
		if u.Output.Assets() != nil {
			continue
		}
		n := u.Output.Amount().Uint64()
		if n >= postCollateralMin && (best < 0 || n < smallest) {
			best, smallest = i, n
		}
	}
	if best < 0 {
		return nil
	}
	reserved := wallet[best].Id
	hash, index := reserved.Id(), reserved.Index()
	isReserved := func(u common.Utxo) bool {
		return u.Id.Index() == index && u.Id.Id() == hash
	}
	need := uint64(lock) + minFee + minPayment
	for _, u := range wallet {
		if isReserved(u) {
			continue
		}
		n := u.Output.Amount().Uint64()
		if n >= need {
			need = 0
			break
		}
		need -= n
	}
	if need != 0 {
		return nil
	}
	inputs := make([]common.Utxo, 0, len(wallet)-1)
	for _, u := range wallet {
		if !isReserved(u) {
			inputs = append(inputs, u)
		}
	}
	return inputs
}

// AssertEscrowOutputZero prevents callers from handing off a reference to
// another output if coin selection or an output encoding changed the order.
func AssertEscrowOutputZero(b ledger.Build, address string, plan EscrowPlan) error {
	raw, err := hex.DecodeString(b.CBOR)
	if err != nil {
		return err
	}
	tx, err := conway.NewConwayTransactionFromCbor(raw)
	if err != nil {
		return err
	}
	if len(tx.Body.TxOutputs) != 0 {
		out := &tx.Body.TxOutputs[0]
		n := out.Amount()
		if out.Address().String() == address && out.Assets() == nil && n.IsInt64() && n.Int64() == plan.Lock && out.Datum() != nil && bytes.Equal(out.Datum().Cbor(), plan.Datum) {
			return nil
		}
	}
	return errors.New("The built transaction does not have the planned escrow as output 0 (address, lock and inline datum), so escrow_ref would point at the wrong output; not returning it.")
}

type postArgs struct {
	Change   string   `json:"changeAddress"`
	Ref      string   `json:"advert_ref"`
	Payload  Payload  `json:"payload"`
	Deadline *float64 `json:"deliver_by_ms"`
}

func RegisterPost(tools map[string]server.Handler, c *provider.Client, d *deployment.Deployment) {
	tools["vector_build_marketplace_post_escrow"] = func(ctx context.Context, raw json.RawMessage) (string, error) {
		var args postArgs
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		text, err := buildMarketPost(ctx, c, d, args)
		if err != nil {
			return render.Failure("build escrow post", err,
				"The wallet needs the lock plus about 1 unit for fees, and one pure 5-unit output kept as collateral",
				"Check the advert is still Active with vector_marketplace_get_supplier"), nil
		}
		return text, nil
	}
}

func buildMarketPost(ctx context.Context, c *provider.Client, d *deployment.Deployment, a postArgs) (string, error) {
	chain, err := ledger.Open(ctx, c, a.Change)
	if err != nil {
		return "", err
	}
	buyer, err := chain.WalletKey()
	if err != nil {
		return "", err
	}
	advert, err := ReadHireableAdvert(ctx, c, d, a.Ref)
	if err != nil {
		return "", err
	}
	// The hireable read validates the outref; use its canonical form for the
	// indexer, the datum and all later lookups.
	parsed, err := postRef(a.Ref)
	if err != nil {
		return "", err
	}
	ref := parsed.String()
	now := time.Now().UnixMilli()
	address, refund := postLegacyEscrowAddress, ""
	if advert.AgentID == "" {
		if err := AssertBeforeSwitch(ctx, c, LegacyEscrowRefusal(ref)); err != nil {
			return "", err
		}
	} else {
		if d == nil {
			return "", errors.New("An identity-marketplace advert needs the identity deployment.")
		}
		address, refund = d.EscrowAddress, a.Change
	}
	var deadline *int64
	if a.Deadline != nil {
		ms := *a.Deadline
		if math.Trunc(ms) != ms || math.Abs(ms) > float64(postMaxSafeMS) {
			return "", errors.New("deliver_by must be a whole number of POSIX milliseconds")
		}
		n := int64(ms)
		deadline = &n
	}
	plan, err := planPostEscrow(advert, ref, buyer.String(), string(a.Payload), now, deadline, refund)
	if err != nil {
		return "", err
	}
	from := now - 60_000
	if advert.AgentID == "" {
		err = AssertAdvertAuthor(ctx, c, ref, advert.Supplier)
	} else if err = AssertIndexerLists(ctx, c, ref, advert.AgentID); err == nil {
		err = CheckListing(ctx, c, d, advert, ref, from, plan.ValidTo)
	}
	if err != nil {
		return "", err
	}
	to, err := common.NewAddress(address)
	if err != nil {
		return "", err
	}
	datum, err := ledger.Datum(plan.Datum)
	if err != nil {
		return "", err
	}
	payment := apollo.Payment{Receiver: to, Lovelace: plan.Lock, Datum: &datum, IsInline: true}
	b, kept, err := finishEscrowPost(chain, &payment, buyer, from, plan.ValidTo)
	if err != nil {
		return "", err
	}
	if err := AssertEscrowOutputZero(b, address, plan); err != nil {
		return "", err
	}
	return postText(b, plan, buyer.String(), advert.AgentID, a.Payload, kept)
}

func finishEscrowPost(chain *ledger.Chain, payment *apollo.Payment, buyer common.Blake2b224, from, until int64) (ledger.Build, bool, error) {
	wallet := chain.Wallet
	reserved := reserveMarketplaceCollateral(wallet, payment.Lovelace)
	if reserved != nil {
		chain.Wallet = reserved
		defer func() { chain.Wallet = wallet }()
	}
	assemble := func() (*ledger.Tx, error) {
		tx, err := chain.NewTx()
		if err != nil {
			return nil, err
		}
		tx.AddPayment(payment).AddRequiredSigner(buyer)
		return tx, nil
	}
	tx, err := assemble()
	if err != nil {
		return ledger.Build{}, false, err
	}
	if err := chain.Window(tx, from, until); err != nil {
		return ledger.Build{}, false, err
	}
	build, err := ledger.Finish(tx, minFee)
	if err == nil || reserved == nil {
		return build, reserved != nil && err == nil, err
	}
	// The lovelace check does not include token-bearing change. Retry with
	// the whole wallet and the same validity bounds, not the failed builder.
	chain.Wallet = wallet
	tx, err = assemble()
	if err != nil {
		return ledger.Build{}, false, err
	}
	tx.SetValidityStart((from - chain.StartMS) / 1000).SetTtl((until - chain.StartMS) / 1000)
	build, err = ledger.Finish(tx, minFee)
	return build, false, err
}

func postText(b ledger.Build, p EscrowPlan, buyer, agentID string, payload Payload, kept bool) (string, error) {
	const role = "buyer (wallet: inputs, fee and collateral)"
	layout := "legacy"
	escrowRef := b.Hash + "#0"
	deliver := render.ISO(p.DeliverBy)
	agent, warn, raise := "", "", ""
	keptText := "yes"
	if !kept {
		keptText = "no"
		warn = "\n**Warning:** no pure 5-unit output was kept aside for the Accept/Reclaim script spends; make sure your wallet still has one afterwards (the change of this Post counts if it is a pure output of at least 5 units)."
	}
	if p.Price+p.SupplierBond < minPayment {
		raise = " (the supplier payout is raised to the 1-unit minimum out of your return)"
	}
	ifNoSubmit := "If it never submits, Reclaim after " + deliver + " returns everything."
	if agentID != "" {
		layout = "identity"
		agent = "**Agent:** did:vector:" + agentID + " (the escrow names it; its receipt must name it too)\n"
		ifNoSubmit = "If it never submits, anybody may Reclaim after " + deliver + ", and everything returns to your address; if the agent's record is revoked or retired first, anybody may return everything at once with vector_build_marketplace_refund_revoked."
	}
	md := fmt.Sprintf("# Unsigned Escrow Post Built (Not Submitted)\n\n"+
		"**Hiring:** `%s` from supplier key `%s`, endpoint host `%s`\n"+"%s**Escrow ref (after submit):** `%s`\n"+
		"**Locked:** %s = price %s + supplier bond %s + buyer bond %s (floored to the min-UTxO of the Submitted datum). "+
		"If the supplier submits, accept within %d s: it receives price + supplier bond and your buyer bond (plus any floor excess) returns%s. "+
		"Miss that window and the supplier may Release and keep everything locked (price + both bonds + any floor excess). %s\n"+
		"**Deliver by:** %s\n**Valid until:** %s (sign and submit before then: a Post that landed later would give the supplier less than its window, so it is not valid after this time and has to be built again)\n"+
		"**Payload hash:** `%s`\n**Estimated fee:** %s\n**Collateral kept aside:** %s%s\n"+
		"**Required signers:** `%s` (%s)\n\n**Unsigned TX CBOR:**\n```\n%s\n```\n\n"+
		"Keep the payload byte-identical for vector_marketplace_send_job (the JSON block below carries it verbatim). %s",
		render.Cell(p.Capability, 80), render.Cell(p.Supplier, 80), render.Cell(p.EndpointHost, 80), agent, escrowRef,
		render.Units(p.Lock), render.Units(p.Price), render.Units(p.SupplierBond), render.Units(p.BuyerBond), acceptWindow/1000,
		raise, ifNoSubmit, deliver, render.ISO(p.ValidTo), p.PromptHash, render.Units(b.Fee), keptText, warn, buyer, role, b.CBOR, signCopy)
	details := map[string]any{
		"escrow_ref": escrowRef, "lock_lovelace": strconv.FormatInt(p.Lock, 10), "deliver_by": p.DeliverBy,
		"valid_to": p.ValidTo, "prompt_hash": p.PromptHash, "payload": payload, "tx_hash": b.Hash,
		"fee": strconv.FormatInt(b.Fee, 10), "collateral_kept": kept, "layout": layout,
		"required_signers": ledger.Signers{{KeyHash: buyer, Roles: []string{role}}},
	}
	if agentID != "" {
		details["agent_id"] = agentID
		details["did"] = "did:vector:" + agentID
	}
	return render.WithJSON(md, details)
}
