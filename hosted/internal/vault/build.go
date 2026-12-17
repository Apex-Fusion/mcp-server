package vault

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"strings"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/delegation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/marketplace"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

type buildArgs struct {
	Change  string `json:"changeAddress"`
	Minutes int    `json:"valid_minutes"`
}

func (a buildArgs) window(chain *ledger.Chain, now int64) (int64, int64, error) {
	now, err := chain.ReadyTime(now)
	if err != nil {
		return 0, 0, err
	}
	return ledger.WindowAt(now, a.Minutes)
}

type openArgs struct {
	buildArgs
	Delegation        string  `json:"delegation"`
	Amount            float64 `json:"amount"`
	OwnerDID          string  `json:"owner_did"`
	OwnerKeyHash      string  `json:"owner_key_hash"`
	OwnerOrganisation string  `json:"owner_organisation"`
}

type payArgs struct {
	buildArgs
	VaultRef      string              `json:"vault_ref"`
	AdvertRef     string              `json:"advert_ref"`
	Payload       marketplace.Payload `json:"payload"`
	LedgerDecides bool                `json:"ledger_decides"`
}

type closeArgs struct {
	buildArgs
	VaultRefs []string `json:"vault_refs"`
}

type localRefusal string

func (e localRefusal) Error() string { return string(e) }

type ruleRefusal string

func (e ruleRefusal) Error() string { return string(e) }

type gapRefusal string

func (e gapRefusal) Error() string { return string(e) }

type impossible struct {
	reason string
	cause  error
}

func (e *impossible) Error() string { return e.cause.Error() }
func (e *impossible) Unwrap() error { return e.cause }

const ledgerDecidesHint = "Pass ledger_decides: true to let the node judge it."

func vaultRefuses(rule string) string {
	return "The vault contract refuses the same payment on chain (Pay: " + rule + ")."
}

func buildOpen(ctx context.Context, c *provider.Client, d *deployment.Deployment, a openArgs, now int64) (string, error) {
	if a.OwnerDID != "" && a.OwnerKeyHash != "" {
		return "", errors.New("Give owner_did or owner_key_hash, not both.")
	}
	if d == nil {
		return "", errors.New(deployment.NotConfigured)
	}
	var owner delegation.Delegator
	if a.OwnerDID != "" {
		id, err := ledger.Identifier(a.OwnerDID)
		if err != nil {
			return "", err
		}
		owner = delegation.Delegator{Type: "Agent", ID: id}
	} else {
		owner = delegation.Delegator{Type: "PrincipalKey", Hash: strings.ToLower(a.OwnerKeyHash)}
		if a.OwnerOrganisation != "" {
			organisation := hex.EncodeToString([]byte(a.OwnerOrganisation))
			owner.Organisation = &organisation
		}
	}
	amount, err := openLovelace(a.Amount)
	if err != nil {
		return "", err
	}
	chain, err := ledger.Open(ctx, c, a.Change)
	if err != nil {
		return "", err
	}
	wallet, err := chain.WalletKey()
	if err != nil {
		return "", err
	}
	walletKey := wallet.String()
	if owner.Type == "PrincipalKey" && owner.Hash == "" {
		owner.Hash = walletKey
	}
	lo, hi, err := a.window(chain, now)
	if err != nil {
		return "", err
	}
	id := strings.ToLower(a.Delegation)
	found, err := delegation.Find(ctx, c, d, id)
	if err != nil {
		return "", err
	}
	if found == nil {
		return "", fmt.Errorf("No live delegation %s: it does not exist or has been undelegated.", id)
	}
	leaf := found.Delegation
	if owner.Type == "PrincipalKey" && owner.Hash == leaf.Delegator.Hash && owner.Organisation == nil && leaf.Delegator.Type == "PrincipalKey" {
		owner.Organisation = leaf.Delegator.Organisation
	}
	if !sameOwner(leaf.Delegator, owner) {
		return "", fmt.Errorf("The delegator of delegation %s is %s, not the owner %s: a vault pays only under a delegation of its owner (Part 2 Section 5.3).", id, ownerText(leaf.Delegator), ownerText(owner))
	}
	if leaf.Value == nil {
		return "", fmt.Errorf("Delegation %s has no value limit, and a vault pays only under one (Part 2 Section 5.3).", id)
	}
	action, resource := delegation.HireAction, delegation.EscrowResource(d.EscrowHash)
	if !delegation.PatternsCover(delegation.PatternsOf(leaf.Actions), action) {
		return "", fmt.Errorf("Delegation %s does not cover the action %s, so a vault could never pay under it.", id, action)
	}
	if !delegation.PatternsCover(delegation.PatternsOf(leaf.Resources), resource) {
		return "", fmt.Errorf("Delegation %s does not cover the resource %s (the escrow script), so a vault could never pay under it.", id, resource)
	}
	raw, err := (datum{kind: liveKind, owner: owner, delegation: id, spent: new(big.Int)}).encode()
	if err != nil {
		return "", err
	}
	payment, err := inlinePayment(d.VaultAddress, raw)
	if err != nil {
		return "", err
	}
	if err := payment.EnsureMinUTXO(chain); err != nil {
		return "", err
	}
	if amount < payment.Lovelace {
		return "", fmt.Errorf("A vault output needs at least %d lovelace (the ledger minimum); %d is less.", payment.Lovelace, amount)
	}
	payment.Lovelace = amount
	tx, err := chain.NewTx()
	if err != nil {
		return "", err
	}
	if err := chain.Window(tx, lo, hi); err != nil {
		return "", err
	}
	tx.AddPayment(payment)
	b, err := ledger.Finish(tx, 0)
	if err != nil {
		return "", err
	}
	if err := assertPayments(b, payment); err != nil {
		return "", err
	}
	ref := b.Hash + "#0"
	var signers ledger.Signers
	signers.Add(walletKey, ledger.WalletRole)
	facts := [][2]string{
		{"Vault (after submit)", ref + " at " + d.VaultAddress + ", " + ada(amount)},
		{"Owner", render.Cell(ownerText(owner), 160)},
		{"Delegation", id},
		{"Limit", limitText(*leaf.Value)},
	}
	return render.BuildText("Vault Opening Built", facts, b, lo, hi, signers, map[string]any{
		"vault_ref": ref, "delegation": id, "amount_lovelace": coinString(amount),
		"per_tx": coinString(leaf.Value.PerTx), "total": coinString(leaf.Value.Total), "period_ms": leaf.Value.PeriodMS,
	}, "")
}

func paymentVault(v datum, limit delegation.ValueLimit, amount, lo, hi int64, decides bool) (next datum, newPeriod bool, err error) {
	if !decides && amount > limit.PerTx {
		return datum{}, false, ruleRefusal(fmt.Sprintf("The payment of %s is above the per-transaction limit of delegation %s: per_tx is %s. The payment is what the hire takes from the vault: price + buyer bond + supplier bond. %s %s", render.AP3X(amount), v.delegation, render.AP3X(limit.PerTx), vaultRefuses("amount <= per_tx"), ledgerDecidesHint))
	}
	next = v
	newPeriod = lo >= v.periodStart+limit.PeriodMS
	next.spent = big.NewInt(amount)
	if newPeriod {
		next.periodStart = hi
	} else {
		next.spent.Add(next.spent, v.spent)
	}
	if !decides && above(next.spent, limit.Total) {
		return datum{}, false, ruleRefusal(fmt.Sprintf("The payment would bring this period's spending to %s, above the total limit of delegation %s: total is %s. The payment of %s is what the hire takes from the vault: price + buyer bond + supplier bond. %s %s", exactAP3X(next.spent), v.delegation, render.AP3X(limit.Total), render.AP3X(amount), vaultRefuses("spent in the period <= total"), ledgerDecidesHint))
	}
	return next, newPeriod, nil
}

func buildPay(ctx context.Context, c *provider.Client, d *deployment.Deployment, a payArgs, now int64) (string, error) {
	if d == nil {
		return "", errors.New(deployment.NotConfigured)
	}
	cannot := func(reason string, err error) error {
		if a.LedgerDecides {
			return &impossible{reason: reason, cause: err}
		}
		return err
	}
	readError := func(reason string, err error) error {
		var local localRefusal
		var link *delegation.ReadRefusal
		var advert *marketplace.AdvertRefusal
		if errors.As(err, &local) || errors.As(err, &link) || errors.As(err, &advert) || errors.Is(err, delegation.ErrNotLive) {
			return cannot(reason, err)
		}
		return err
	}
	chain, err := ledger.Open(ctx, c, a.Change)
	if err != nil {
		return "", err
	}
	wallet, err := chain.WalletKey()
	if err != nil {
		return "", err
	}
	if err := collateral(chain); err != nil {
		return "", err
	}
	lo, hi, err := a.window(chain, now)
	if err != nil {
		return "", err
	}
	out, err := readVault(ctx, c, d, a.VaultRef)
	if err != nil {
		return "", readError("no_vault", err)
	}
	ref, v := out.ref, out.vault
	if v.kind != liveKind {
		return "", cannot("vault_not_live", fmt.Errorf("Vault %s holds an escrow refund (Returned): only its owner can close it, and it cannot pay. %s", ref, vaultRefuses("a Returned output cannot pay")))
	}
	if !a.LedgerDecides && out.utxo.Output.Assets() != nil {
		return "", ruleRefusal(fmt.Sprintf("Vault %s holds assets other than AP3X, so it cannot pay; its owner can close it. %s %s", ref, vaultRefuses("the vault input holds AP3X only"), ledgerDecidesHint))
	}
	links, gap, err := delegation.ChainToGap(ctx, c, d, v.delegation)
	if err != nil {
		return "", readError("no_delegation", err)
	}
	if gap != nil && !a.LedgerDecides {
		return "", gapRefusal(gap.Reason)
	}
	leaf := links[0].Delegation
	if !a.LedgerDecides && !sameOwner(leaf.Delegator, v.owner) {
		return "", ruleRefusal(fmt.Sprintf("The delegator of delegation %s is not the owner of vault %s. %s %s", v.delegation, ref, vaultRefuses("the delegator of the delegation is the owner of the vault"), ledgerDecidesHint))
	}
	if leaf.Value == nil {
		return "", cannot("no_delegation", fmt.Errorf("Delegation %s has no value limit, and a vault pays only under one (Part 2 Section 5.3). %s", v.delegation, vaultRefuses("the delegation has a value limit")))
	}
	records, err := delegation.ChainRecords(ctx, c, d, links, gap == nil)
	if err != nil {
		return "", readError("no_delegation", err)
	}
	if !a.LedgerDecides {
		problems := delegation.UseProblems(links, identity.ByID(records), delegation.HireAction, delegation.EscrowResource(d.EscrowHash), lo, hi)
		if len(problems) != 0 {
			return "", ruleRefusal(fmt.Sprintf("The delegation %s cannot be used for this payment (Part 2 Section 5.2). %s %s The builder found: %s.", v.delegation, vaultRefuses("the use checks of the delegation"), ledgerDecidesHint, strings.Join(problems, "; ")))
		}
	}
	var advert marketplace.Advert
	if a.LedgerDecides {
		advert, err = marketplace.ReadAdvertFromNode(ctx, c, d, a.AdvertRef)
	} else {
		advert, err = marketplace.ReadHireableAdvert(ctx, c, d, a.AdvertRef)
	}
	if err != nil {
		return "", readError("no_advert", err)
	}
	advertRef, err := canonicalRef(a.AdvertRef)
	if err != nil {
		return "", cannot("no_advert", err)
	}
	if a.LedgerDecides {
		if refusal := marketplace.FleetAdvertRefusal(advertRef, advert.Capability); refusal != "" {
			return "", cannot("advert_terms", errors.New(refusal))
		}
	} else if advert.AgentID == "" {
		return "", fmt.Errorf("Advert %s is a legacy advert; a vault pays only identity-marketplace escrows. %s", advertRef, vaultRefuses("the escrow outputs at the identity escrow address hold at least the amount that leaves the vault"))
	}
	refund, err := (datum{kind: returnedKind, owner: v.owner}).encode()
	if err != nil {
		return "", err
	}
	plan, err := marketplace.PlanVaultEscrow(advert, advertRef, leaf.DelegateKey, string(a.Payload), lo, hi, d.VaultAddress, refund, !a.LedgerDecides)
	if err != nil {
		var refusal *marketplace.PlanRefusal
		if a.LedgerDecides && errors.As(err, &refusal) {
			switch refusal.Fault {
			case "advert_retired":
				return "", cannot("no_advert", err)
			case "buyer_is_supplier", "advert_terms":
				return "", cannot(refusal.Fault, err)
			}
		}
		return "", err
	}
	if !a.LedgerDecides {
		if err := marketplace.AssertIndexerLists(ctx, c, advertRef, advert.AgentID); err != nil {
			return "", err
		}
		if err := marketplace.CheckListing(ctx, c, d, advert, advertRef, lo, hi); err != nil {
			return "", err
		}
	}
	next, newPeriod, err := paymentVault(v, *leaf.Value, plan.Lock, lo, hi, a.LedgerDecides)
	if err != nil {
		return "", err
	}
	raw, err := next.encode()
	if err != nil {
		return "", err
	}
	continued, err := inlinePayment(d.VaultAddress, raw)
	if err != nil {
		return "", err
	}
	if err := continued.EnsureMinUTXO(chain); err != nil {
		return "", err
	}
	kept := out.lovelace - plan.Lock
	if kept < continued.Lovelace {
		return "", cannot("below_minimum", fmt.Errorf("Vault %s holds %s: after the payment of %s it would keep %s, below the %s its output needs. The ledger refuses an output below its minimum. Pay less, or have the owner add to a new vault.", ref, render.AP3X(out.lovelace), render.AP3X(plan.Lock), render.AP3X(kept), render.AP3X(continued.Lovelace)))
	}
	continued.Lovelace = kept
	escrow, err := inlinePayment(d.EscrowAddress, plan.Datum)
	if err != nil {
		return "", err
	}
	escrow.Lovelace = plan.Lock
	vaultScript, err := readRef(ctx, c, d)
	if err != nil {
		return "", readError("no_vault", err)
	}
	refs := make([]common.Utxo, 1, 1+len(links)+len(records))
	refs[0] = vaultScript
	for _, link := range links {
		refs = append(refs, link.UTxO)
	}
	for _, record := range records {
		refs = append(refs, record.UTxO)
	}
	chain.Refs = ledger.Dedup(refs)
	chain.UseNodeEvaluation = a.LedgerDecides
	tx, err := chain.NewTx()
	if err != nil {
		return "", err
	}
	if err := chain.Window(tx, lo, hi); err != nil {
		return "", err
	}
	tx.Spend(out.utxo, spendRedeemer(0))
	tx.AddPayment(escrow).AddPayment(continued)
	var signers ledger.Signers
	signers.Add(leaf.DelegateKey, "delegate key of delegation "+v.delegation)
	if err := requireSigners(tx, signers); err != nil {
		return "", err
	}
	b, err := ledger.Finish(tx, 0)
	if err != nil {
		if a.LedgerDecides {
			return "", payEvidence(err, paymentAttempt{
				amount: plan.Lock, spent: next.spent, limit: *leaf.Value, newPeriod: newPeriod, gap: gap, child: links[len(links)-1].ID,
			}, ref, d.VaultHash)
		}
		return "", err
	}
	if err := assertPayments(b, escrow, continued); err != nil {
		return "", err
	}
	signers.Add(wallet.String(), ledger.WalletRole)
	return paySuccess(a, b, lo, hi, signers, plan, leaf.DelegateKey, advert.AgentID, next, kept, newPeriod, *leaf.Value)
}

func buildClose(ctx context.Context, c *provider.Client, d *deployment.Deployment, a closeArgs, now int64) (string, error) {
	if d == nil {
		return "", errors.New(deployment.NotConfigured)
	}
	chain, err := ledger.Open(ctx, c, a.Change)
	if err != nil {
		return "", err
	}
	wallet, err := chain.WalletKey()
	if err != nil {
		return "", err
	}
	if err := collateral(chain); err != nil {
		return "", err
	}
	lo, hi, err := a.window(chain, now)
	if err != nil {
		return "", err
	}
	if len(a.VaultRefs) == 0 {
		return "", errors.New("Name at least one vault output to close.")
	}
	vaults := make([]output, 0, len(a.VaultRefs))
	seen := make(map[string]bool, len(a.VaultRefs))
	for _, name := range a.VaultRefs {
		out, err := readVault(ctx, c, d, name)
		if err != nil {
			return "", err
		}
		if seen[out.ref] {
			return "", errors.New("A vault output is named twice.")
		}
		seen[out.ref] = true
		vaults = append(vaults, out)
	}
	script, err := readRef(ctx, c, d)
	if err != nil {
		return "", err
	}
	refs := []common.Utxo{script}
	var signers ledger.Signers
	owners := make(map[string]string)
	for _, out := range vaults {
		o := out.vault.owner
		role := "owner of vault " + out.ref
		if o.Type == "PrincipalKey" {
			signers.Add(o.Hash, role)
			continue
		}
		controller, ok := owners[o.ID]
		if !ok {
			r, err := identity.Require(ctx, c, d, o.ID, "record of the vault owner")
			if err != nil {
				return "", err
			}
			controller = identity.KeyHash(r.Record.Controller)
			owners[o.ID] = controller
			refs = append(refs, r.UTxO)
		}
		signers.Add(controller, "controller of did:vector:"+o.ID+", "+role)
	}
	chain.Refs = ledger.Dedup(refs)
	tx, err := chain.NewTx()
	if err != nil {
		return "", err
	}
	if err := chain.Window(tx, lo, hi); err != nil {
		return "", err
	}
	var total int64
	closing := make([]string, 0, len(vaults))
	listed := make([]map[string]any, 0, len(vaults))
	redeemer := spendRedeemer(1)
	for _, out := range vaults {
		tx.Spend(out.utxo, redeemer)
		if out.lovelace > math.MaxInt64-total {
			return "", errors.New("The total lovelace of the vaults exceeds the supported range.")
		}
		total += out.lovelace
		closing = append(closing, fmt.Sprintf("%s (%s, %s, owner %s)", out.ref, out.vault.kind, ada(out.lovelace), render.Cell(ownerText(out.vault.owner), 120)))
		listed = append(listed, map[string]any{"vault_ref": out.ref, "kind": out.vault.kind, "lovelace": coinString(out.lovelace)})
	}
	if err := requireSigners(tx, signers); err != nil {
		return "", err
	}
	b, err := ledger.Finish(tx, 0)
	if err != nil {
		return "", err
	}
	signers.Add(wallet.String(), ledger.WalletRole)
	facts := [][2]string{{"Closing", strings.Join(closing, "; ")}, {"To your wallet", ada(total) + ", less the fee"}}
	return render.BuildText("Vault Close Built", facts, b, lo, hi, signers, map[string]any{"vaults": listed, "total_lovelace": coinString(total)}, "")
}

func requireSigners(tx *ledger.Tx, signers ledger.Signers) error {
	for _, signer := range signers {
		var h common.Blake2b224
		if err := h.UnmarshalText([]byte(signer.KeyHash)); err != nil {
			return err
		}
		tx.AddRequiredSigner(h)
	}
	return nil
}

func assertPayments(b ledger.Build, plans ...*apollo.Payment) error {
	raw, err := hex.DecodeString(b.CBOR)
	if err != nil {
		return err
	}
	tx, err := conway.NewConwayTransactionFromCbor(raw)
	if err != nil {
		return err
	}
	outputs := tx.Outputs()
	for i, want := range plans {
		if i < len(outputs) {
			out := outputs[i]
			inline := out.Datum()
			amount := out.Amount()
			if out.Address().String() == want.Receiver.String() && amount.IsInt64() && amount.Int64() == want.Lovelace && out.Assets() == nil && inline != nil && bytes.Equal(inline.Cbor(), want.Datum.Cbor()) {
				continue
			}
		}
		return fmt.Errorf("Output %d of the built transaction does not match the planned payment. Nothing was built.", i)
	}
	return nil
}

func above(x *big.Int, cap int64) bool {
	if x.IsInt64() {
		return x.Int64() > cap
	}
	return x.Sign() > 0
}
func coinString(n int64) string { return strconv.FormatInt(n, 10) }
func ada(n int64) string        { return render.Units(n) + " AP3X" }
func limitText(l delegation.ValueLimit) string {
	return fmt.Sprintf("%s per payment, %s per period of %d ms", ada(l.PerTx), ada(l.Total), l.PeriodMS)
}

func fullUnits(n *big.Int) string {
	if n.IsInt64() {
		return render.Units(n.Int64())
	}
	magnitude := new(big.Int).Abs(n)
	whole, fraction := new(big.Int), new(big.Int)
	whole.QuoRem(magnitude, big.NewInt(lovelacePerAP3X), fraction)
	sign := ""
	if n.Sign() < 0 {
		sign = "-"
	}
	return fmt.Sprintf("%s%s.%06d", sign, whole, fraction.Int64())
}

func exactAP3X(n *big.Int) string {
	if n.IsInt64() {
		return render.AP3X(n.Int64())
	}
	return strings.TrimRight(strings.TrimRight(fullUnits(n), "0"), ".") + " AP3X (" + n.String() + " lovelace)"
}
