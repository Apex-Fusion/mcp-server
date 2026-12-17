package attestation

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const attestationRefEnv = "VECTOR_IDENTITY_ATTESTATION_REF_UTXO"

func (f family) referenceScript(ctx context.Context) (common.Utxo, error) {
	ref := f.d.AttestationRef
	if ref == "" {
		return common.Utxo{}, errors.New(attestationRefEnv + " is not set: it names the UTxO that holds the attestation reference script, a value published with the deployment.")
	}
	rows, err := f.c.ByRef(ctx, []string{ref})
	if err != nil {
		return common.Utxo{}, err
	}
	label := fmt.Sprintf("The attestation reference script %s (%s)", ref, attestationRefEnv)
	i := slices.IndexFunc(rows, func(u common.Utxo) bool { return ledger.Ref(u) == ref })
	if i < 0 {
		return common.Utxo{}, errors.New(label + " is not an unspent output on the node.")
	}
	script := rows[i].Output.ScriptRef()
	if script == nil {
		return common.Utxo{}, errors.New(label + " holds no script.")
	}
	if hash := script.Hash().String(); hash != f.d.AttestationHash {
		return common.Utxo{}, fmt.Errorf("%s holds script %s, not %s.", label, hash, f.d.AttestationHash)
	}
	return rows[i], nil
}

type build struct {
	chain  *ledger.Chain
	wallet string
	lo, hi int64
}

func (f family) wallet(ctx context.Context, change string) (build, error) {
	chain, err := ledger.Open(ctx, f.c, change)
	if err != nil {
		return build{}, err
	}
	wallet, err := chain.WalletKey()
	if err != nil {
		return build{}, err
	}
	if err := chain.CheckCollateral(); err != nil {
		return build{}, errors.New("Collateral required: the wallet must hold one pure AP3X output of at least 5 AP3X. The builder refuses to build without it: the ledger needs collateral for a transaction that runs a script.")
	}
	return build{chain: chain, wallet: wallet.String()}, nil
}

func (b build) newTx(refs []common.Utxo) (*ledger.Tx, error) {
	b.chain.Refs = ledger.Dedup(refs)
	tx, err := b.chain.NewTx()
	if err != nil {
		return nil, err
	}
	if err := b.chain.Window(tx, b.lo, b.hi); err != nil {
		return nil, err
	}
	return tx, nil
}

func (b build) finish(tx *ledger.Tx, signers *ledger.Signers) (ledger.Build, error) {
	for _, s := range *signers {
		var key common.Blake2b224
		if err := key.UnmarshalText([]byte(s.KeyHash)); err != nil {
			return ledger.Build{}, err
		}
		tx.AddRequiredSigner(key)
	}
	result, err := ledger.Finish(tx, 0)
	if err != nil {
		return ledger.Build{}, err
	}
	signers.Add(b.wallet, ledger.WalletRole)
	return result, nil
}

func payAttestation(tx *ledger.Tx, address string, amount int64, unit apollo.Unit, a datum) error {
	addr, err := common.NewAddress(address)
	if err != nil {
		return err
	}
	inline, err := ledgerData(datumData(a))
	if err != nil {
		return err
	}
	// Apollo raises this payment to the ledger minimum when the datum needs it.
	tx.PayToContract(addr, &inline, amount, unit)
	return nil
}

func builtOutput(b ledger.Build, address string, unit apollo.Unit) (int, int64, error) {
	wire, err := hex.DecodeString(b.CBOR)
	if err != nil {
		return 0, 0, err
	}
	var tx conway.ConwayTransaction
	if err := tx.UnmarshalCBOR(wire); err != nil {
		return 0, 0, err
	}
	var policy common.Blake2b224
	if err := policy.UnmarshalText([]byte(unit.PolicyId)); err != nil {
		return 0, 0, err
	}
	name, err := hex.DecodeString(unit.Name)
	if err != nil {
		return 0, 0, err
	}
	for i, output := range tx.Outputs() {
		if assets := output.Assets(); assets != nil && output.Address().String() == address {
			qty := assets.Asset(policy, name)
			if qty != nil && qty.IsInt64() && qty.Int64() == 1 {
				return i, output.Amount().Int64(), nil
			}
		}
	}
	return 0, 0, errors.New("The built transaction has no output that holds the record token; nothing is returned.")
}

func issuerRole(id string) string {
	return "issuer (listed with the assertion purpose in " + did(id) + ")"
}

func (f family) attest(ctx context.Context, in attestArgs) (string, error) {
	subjectID, err := ledger.Identifier(in.Subject)
	if err != nil {
		return "", err
	}
	var issuerID string
	if in.IssuerDID != "" {
		issuerID, err = ledger.Identifier(in.IssuerDID)
		if err != nil {
			return "", err
		}
	}
	if in.EnvelopeSig != "" && in.IssuedAt == nil {
		return "", errors.New("envelope_sig needs issued_at: pass the issued_at of the build whose Sig_structure the issuer signed.")
	}
	b, err := f.wallet(ctx, in.Change)
	if err != nil {
		return "", err
	}
	b.lo, b.hi, err = attestWindow(time.Now().UnixMilli(), int(in.Minutes), (*int64)(in.IssuedAt))
	if err != nil {
		return "", err
	}
	deposit, err := depositAmount(in.Deposit)
	if err != nil {
		return "", err
	}
	a := datum{
		Subject: subjectID, IssuerID: issuerID, Issuer: strings.ToLower(in.Issuer), Type: typeCode(in.Type),
		Format: (*int64)(in.Format), Profile: strings.ToLower(in.Profile), Digest: strings.ToLower(in.Digest), EnvelopeSig: strings.ToLower(in.EnvelopeSig),
		IssuedAt: b.hi, ValidFrom: (*int64)(in.ValidFrom), ValidUntil: (*int64)(in.ValidUntil), Solicited: in.Solicited,
		Links: make([]link, len(in.Links)),
	}
	if in.Locator != nil {
		a.Locator = new(hex.EncodeToString([]byte(*in.Locator)))
	}
	for i, l := range in.Links {
		a.Links[i] = link{int64(slices.Index(relationNames[:], l.Rel)), strings.ToLower(l.Target)}
	}
	if err := refuse("attestation", attestationProblems(a)); err != nil {
		return "", err
	}
	message, err := sigStructure(a)
	if err != nil {
		return "", err
	}
	if a.EnvelopeSig != "" && !envelopeVerifies(a, message) {
		return "", fmt.Errorf("envelope_sig does not verify with the issuer key over the Sig_structure for issued_at %d (%s): sign exactly the sig_structure bytes that a build with this issued_at returns.", b.hi, iso(b.hi))
	}
	subject, err := identity.Require(ctx, f.c, f.d, subjectID, "record of the subject")
	if err != nil {
		return "", err
	}
	script, err := f.referenceScript(ctx)
	if err != nil {
		return "", err
	}
	refs := []common.Utxo{script, subject.UTxO}
	var signers ledger.Signers
	issuerHash := identity.KeyHash(a.Issuer)
	if a.IssuerID == "" {
		signers.Add(issuerHash, "issuer")
	} else {
		issuer, err := identity.WithAncestors(ctx, f.c, f.d, a.IssuerID, "record of the issuer")
		if err != nil {
			return "", err
		}
		status, err := identity.Effective(issuer[0].Record, identity.ByID(issuer), b.lo, b.hi)
		if err != nil {
			return "", err
		}
		if status != "Active" {
			return "", fmt.Errorf("The issuer %s is %s; a registered issuer must be Active to attest (Part 2 Section 4.1).", did(a.IssuerID), status)
		}
		if !identity.ActiveKey(issuer[0].Record, issuerHash, identity.PurposeAssertion) {
			return "", fmt.Errorf("%s does not list the issuer key %s with the assertion purpose (Part 2 Section 4.1, active_key).", did(a.IssuerID), issuerHash)
		}
		for _, record := range issuer {
			refs = append(refs, record.UTxO)
		}
		signers.Add(issuerHash, issuerRole(a.IssuerID))
	}
	if a.Solicited {
		signers.Add(identity.KeyHash(subject.Record.Controller), "controller of the subject "+did(subject.ID)+" (solicited)")
	}
	seed, err := ledger.Seed(b.chain.Wallet)
	if err != nil {
		return "", err
	}
	seedRef := ledger.Ref(seed)
	id := ledger.IdentifierFromSeed(seed)
	token := apollo.NewUnit(f.d.AttestationHash, id, 1)
	redeemer, err := attestRedeemer(seedRef)
	if err != nil {
		return "", err
	}
	tx, err := b.newTx(refs)
	if err != nil {
		return "", err
	}
	tx.AddSeed(seed)
	tx.Issue(token, redeemer)
	if err := payAttestation(tx, f.d.AttestationAddress, deposit, token, a); err != nil {
		return "", err
	}
	result, err := b.finish(tx, &signers)
	if err != nil {
		return "", err
	}
	index, amount, err := builtOutput(result, f.d.AttestationAddress, token)
	if err != nil {
		return "", err
	}
	return attestText(f.d.AttestationAddress, id, seedRef, issuerHash, a, result, b, signers, index, amount, message)
}

type issuerAuthority struct {
	signers ledger.Signers
	refs    []common.Utxo
	who     string
}

func (f family) authority(ctx context.Context, a datum, by string) (issuerAuthority, error) {
	var issuer *identity.Entry
	if a.IssuerID != "" {
		entry, err := identity.Require(ctx, f.c, f.d, a.IssuerID, "record of the issuer")
		if err != nil {
			return issuerAuthority{}, err
		}
		issuer = &entry
	}
	return chooseAuthority(a, by, issuer)
}

// RevokeAtt and Withdraw check the current key purposes, but not the issuer's
// effective status. A tombstone still has a controller.
func chooseAuthority(a datum, by string, issuer *identity.Entry) (issuerAuthority, error) {
	hash := identity.KeyHash(a.Issuer)
	var authority issuerAuthority
	if issuer == nil {
		if by == "controller" {
			return authority, errors.New(`This attestation has no issuer_id, so it has no issuer record and no controller: only the issuer key can sign (by: "issuer").`)
		}
		authority.signers.Add(hash, "issuer")
		authority.who = "the issuer key " + hash
		return authority, nil
	}
	listed := identity.ActiveKey(issuer.Record, hash, identity.PurposeAssertion)
	issuerDID := did(issuer.ID)
	authority.refs = []common.Utxo{issuer.UTxO}
	if by == "issuer" || by == "" && listed {
		if !listed {
			return issuerAuthority{}, fmt.Errorf(`The issuer key %s is no longer listed with the assertion purpose in %s, so it has no authority (Part 2 Section 4.1): the controller of the issuer record signs instead (by: "controller").`, hash, issuerDID)
		}
		authority.signers.Add(hash, issuerRole(issuer.ID))
		authority.who = fmt.Sprintf("the issuer key %s, listed in %s", hash, issuerDID)
	} else {
		authority.signers.Add(identity.KeyHash(issuer.Record.Controller), "controller of the issuer "+issuerDID)
		authority.who = "the controller of the issuer " + issuerDID
	}
	return authority, nil
}

func (f family) beginSpend(ctx context.Context, in spendArgs) (build, *entry, error) {
	b, err := f.wallet(ctx, in.Change)
	if err != nil {
		return build{}, nil, err
	}
	b.lo, b.hi, err = ledger.WindowAt(time.Now().UnixMilli(), int(in.Minutes))
	if err != nil {
		return build{}, nil, err
	}
	current, err := f.find(ctx, strings.ToLower(in.ID), false)
	if err != nil {
		return build{}, nil, err
	}
	if current == nil {
		return build{}, nil, fmt.Errorf("No attestation %s at %s: it does not exist, has been withdrawn, or is not confirmed yet.", strings.ToLower(in.ID), f.d.AttestationAddress)
	}
	return b, current, nil
}

func (f family) spendTx(ctx context.Context, b build, current *entry, redeemer common.Datum, refs []common.Utxo) (*ledger.Tx, error) {
	script, err := f.referenceScript(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := b.newTx(append([]common.Utxo{script}, refs...))
	if err != nil {
		return nil, err
	}
	tx.Spend(current.utxo, redeemer)
	return tx, nil
}

type keptPlan struct {
	redeemer common.Datum
	next     datum
	signers  ledger.Signers
	refs     []common.Utxo
	summary  string
}

func (f family) keep(ctx context.Context, b build, current *entry, k *keptPlan) (ledger.Build, int, int64, error) {
	tx, err := f.spendTx(ctx, b, current, k.redeemer, k.refs)
	if err != nil {
		return ledger.Build{}, 0, 0, err
	}
	token := apollo.NewUnit(f.d.AttestationHash, current.id, 1)
	amount := current.utxo.Output.Amount()
	if !amount.IsInt64() {
		return ledger.Build{}, 0, 0, errors.New("The attestation output holds an amount outside the transaction builder's range.")
	}
	if err := payAttestation(tx, f.d.AttestationAddress, amount.Int64(), token, k.next); err != nil {
		return ledger.Build{}, 0, 0, err
	}
	result, err := b.finish(tx, &k.signers)
	if err != nil {
		return ledger.Build{}, 0, 0, err
	}
	index, lovelace, err := builtOutput(result, f.d.AttestationAddress, token)
	return result, index, lovelace, err
}

func (f family) revoke(ctx context.Context, in revokeArgs) (string, error) {
	reason := int64(in.Reason)
	if reason < 0 || reason > maxSafe {
		return "", errors.New("The revocation reason must be a whole number from 0 (unspecified) up.")
	}
	b, current, err := f.beginSpend(ctx, in.spendArgs)
	if err != nil {
		return "", err
	}
	a := current.a
	if a.Revoked != nil {
		return "", fmt.Errorf("The attestation %s was revoked at %s (reason %s); it cannot be revoked again. The issuer can withdraw it from %s.", current.id, iso(a.Revoked.At), a.Revoked.Reason, iso(*withdrawableFrom(a)))
	}
	authority, err := f.authority(ctx, a, in.By)
	if err != nil {
		return "", err
	}
	redeemer, err := revokeRedeemer(reason)
	if err != nil {
		return "", err
	}
	a.Revoked = &revocation{At: b.lo, Reason: big.NewInt(reason)}
	k := keptPlan{redeemer: redeemer, next: a, signers: authority.signers, refs: authority.refs,
		summary: fmt.Sprintf("revoked at %s with reason %d, signed by %s", iso(b.lo), reason, authority.who)}
	result, index, amount, err := f.keep(ctx, b, current, &k)
	if err != nil {
		return "", err
	}
	facts := keptFacts(f.d.AttestationAddress, current.id, "RevokeAtt", k, index, amount)
	return render.BuildText("Attestation Revocation Built", facts, result, b.lo, b.hi, k.signers, map[string]any{
		"attestation": current.id, "action": "RevokeAtt", "revoked_at": b.lo, "reason": reason, "withdrawable_from": withdrawableFrom(k.next),
		"attestation_output_index": index, "attestation_lovelace": amountText(amount),
	}, "")
}

func (f family) contest(ctx context.Context, in contestArgs) (string, error) {
	reply := anchor{URI: hex.EncodeToString([]byte(in.URI)), SHA256: strings.ToLower(in.SHA256)}
	if err := refuse("contest anchor", anchorProblems(reply)); err != nil {
		return "", err
	}
	b, current, err := f.beginSpend(ctx, in.spendArgs)
	if err != nil {
		return "", err
	}
	a := current.a
	subject, err := identity.Require(ctx, f.c, f.d, a.Subject, "record of the subject")
	if err != nil {
		return "", err
	}
	redeemer, err := contestRedeemer()
	if err != nil {
		return "", err
	}
	verb := "the subject contests"
	if a.Contested != nil {
		verb = "the subject replaces its earlier reply to"
	}
	issuer := did(a.IssuerID)
	if a.IssuerID == "" {
		issuer = "the issuer key " + identity.KeyHash(a.Issuer)
	}
	a.Contested = &reply
	k := keptPlan{redeemer: redeemer, next: a, refs: []common.Utxo{subject.UTxO}, summary: verb + " the attestation of " + issuer}
	k.signers.Add(identity.KeyHash(subject.Record.Controller), "controller of the subject "+did(subject.ID))
	result, index, amount, err := f.keep(ctx, b, current, &k)
	if err != nil {
		return "", err
	}
	facts := append(keptFacts(f.d.AttestationAddress, current.id, "Contest", k, index, amount),
		[2]string{"Reply", fmt.Sprintf("%s (SHA-256 %s)", render.Cell(in.URI, 256), reply.SHA256)})
	return render.BuildText("Attestation Contest Built", facts, result, b.lo, b.hi, k.signers, map[string]any{
		"attestation": current.id, "action": "Contest", "contested_uri": in.URI, "contested_sha256": reply.SHA256,
		"attestation_output_index": index, "attestation_lovelace": amountText(amount),
	}, "")
}

func (f family) withdraw(ctx context.Context, in withdrawArgs) (string, error) {
	b, current, err := f.beginSpend(ctx, in.spendArgs)
	if err != nil {
		return "", err
	}
	a := current.a
	from := withdrawableFrom(a)
	if from == nil {
		return "", fmt.Errorf("The attestation %s is active and has no valid_until: it can be withdrawn only 90 days after it is revoked. Revoke it first (vector_build_attestation_revoke).", current.id)
	}
	if b.lo < *from {
		var after string
		if a.Revoked != nil && a.Revoked.At+days90 == *from {
			after = "its revocation at " + iso(a.Revoked.At)
		} else {
			after = "its valid_until " + iso(*a.ValidUntil)
		}
		first := (*from + 60_000 + 999) / 1000 * 1000
		return "", fmt.Errorf("The attestation %s can be withdrawn from %s (90 days after %s). Build again at or after %s.", current.id, iso(*from), after, iso(first))
	}
	authority, err := f.authority(ctx, a, in.By)
	if err != nil {
		return "", err
	}
	redeemer, err := withdrawRedeemer()
	if err != nil {
		return "", err
	}
	burn, err := burnRedeemer()
	if err != nil {
		return "", err
	}
	tx, err := f.spendTx(ctx, b, current, redeemer, authority.refs)
	if err != nil {
		return "", err
	}
	tx.Issue(apollo.NewUnit(f.d.AttestationHash, current.id, -1), burn)
	result, err := b.finish(tx, &authority.signers)
	if err != nil {
		return "", err
	}
	facts := [][2]string{
		{"Attestation", current.id}, {"Subject", did(a.Subject)},
		{"Action", "Withdraw with Burn of the attestation token, signed by " + render.Cell(authority.who, 200)},
		{"Released", fmt.Sprintf("%s return to the wallet (less the fee); withdrawable since %s", ada(current.lovelace), iso(*from))},
	}
	return render.BuildText("Attestation Withdrawal Built", facts, result, b.lo, b.hi, authority.signers, map[string]any{
		"attestation": current.id, "action": "Withdraw", "released_lovelace": current.lovelace, "withdrawable_from": from,
	}, "")
}
