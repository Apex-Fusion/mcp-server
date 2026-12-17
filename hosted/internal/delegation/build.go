package delegation

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
)

const refEnv = "VECTOR_IDENTITY_DELEGATION_REF_UTXO"

// The central schema checks bounds and integers. Float fields accept both JSON 1 and JSON 1.0.
type buildArgs struct {
	ChangeAddress string  `json:"changeAddress"`
	ValidMinutes  float64 `json:"valid_minutes"`
}

type delegateArgs struct {
	buildArgs
	Delegate        string     `json:"delegate"`
	DelegateKey     string     `json:"delegate_key"`
	PrincipalKey    string     `json:"principal_key"`
	Organisation    *string    `json:"organisation"`
	Delegator       string     `json:"delegator"`
	DelegatorSigner *string    `json:"delegator_signer"`
	Parent          string     `json:"parent"`
	Actions         []string   `json:"actions"`
	Resources       []string   `json:"resources"`
	NotBefore       *float64   `json:"not_before"`
	NotAfter        float64    `json:"not_after"`
	Remaining       float64    `json:"remaining"`
	Purpose         string     `json:"purpose"`
	Limit           *limitArgs `json:"value_limit"`
}

type limitArgs struct {
	PerTx    float64 `json:"per_tx"`
	Total    float64 `json:"total"`
	PeriodMS float64 `json:"period_ms"`
}

type undelegateArgs struct {
	buildArgs
	Delegation string `json:"delegation"`
	Signer     string `json:"signer"`
}

func keyRef(s string) string {
	if len(s) == 64 {
		return identity.KeyHash(strings.ToLower(s))
	}
	return strings.ToLower(s)
}

func (a delegateArgs) delegatorInput() (Delegator, string, error) {
	var unset Delegator
	if a.PrincipalKey != "" && a.Delegator != "" {
		return unset, "", errors.New("Give principal_key or delegator, not both: a delegation has one delegator.")
	}
	if a.Organisation != nil && a.PrincipalKey == "" {
		return unset, "", errors.New("organisation goes only with principal_key.")
	}
	if a.DelegatorSigner != nil && a.Delegator == "" {
		return unset, "", errors.New("delegator_signer goes only with delegator.")
	}
	if a.Parent != "" {
		if a.PrincipalKey != "" {
			return unset, "", errors.New("A sub-delegation's delegator is the parent's delegate agent, never a principal key: leave out principal_key.")
		}
		if a.DelegatorSigner != nil {
			return unset, "", errors.New("In a sub-delegation the parent's delegate key signs for the delegator: leave out delegator_signer.")
		}
		if a.Delegator == "" {
			return unset, "", nil
		}
		id, err := ledger.Identifier(a.Delegator)
		return Delegator{Type: agent, ID: id}, "", err
	}
	if a.PrincipalKey != "" {
		d := Delegator{Type: principalKey, Hash: keyRef(a.PrincipalKey)}
		if a.Organisation != nil {
			s := encText(*a.Organisation)
			d.Organisation = &s
		}
		return d, "", nil
	}
	if a.Delegator == "" {
		return unset, "", errors.New("Name the delegator: a principal key or a registered agent (or a parent delegation, for a sub-delegation).")
	}
	signer := "controller"
	if a.DelegatorSigner != nil {
		s := ledger.Trim(*a.DelegatorSigner)
		if !strings.EqualFold(s, "controller") {
			if !fixedHex(s, 28) && !fixedHex(s, 32) {
				return unset, "", errors.New("delegator_signer must be 'controller', a key hash (56 hex) or an Ed25519 public key (64 hex).")
			}
			signer = keyRef(s)
		}
	}
	id, err := ledger.Identifier(a.Delegator)
	return Delegator{Type: agent, ID: id}, signer, err
}

func apexToLovelace(v float64) (int64, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("Amount must be a finite number, got %g", v)
	}
	if v == 0 {
		return 0, nil
	}
	text := strconv.FormatFloat(v, 'f', -1, 64)
	if v < 0 {
		return 0, fmt.Errorf("Amount must not be negative, got %s", text)
	}
	if v < 0.000001 || v >= 1e21 {
		return 0, fmt.Errorf("Amount is out of range: %s", strconv.FormatFloat(v, 'g', -1, 64))
	}
	whole, fraction, _ := strings.Cut(text, ".")
	if len(fraction) > 6 {
		return 0, fmt.Errorf("Amount has more than 6 decimal places (%s); AP3X is divisible to 6 places (1 lovelace).", text)
	}
	n, err := strconv.ParseInt(whole+fraction+"000000"[:6-len(fraction)], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("Amount is out of range: %s", text)
	}
	return n, nil
}

func (a delegateArgs) planDatum(delegator Delegator, delegateID string, parent *Entry, lo int64) (Datum, error) {
	d := Datum{Delegator: delegator, Delegate: delegateID, DelegateKey: keyRef(a.DelegateKey),
		NotBefore: lo, NotAfter: int64(a.NotAfter), Depth: 1, Remaining: int64(a.Remaining), Purpose: strings.ToLower(a.Purpose),
		Actions: make([]string, len(a.Actions)), Resources: make([]string, len(a.Resources))}
	if parent != nil {
		d.Parent = parent.ID
		d.Depth = parent.Delegation.Depth + 1
		d.NotBefore = max(lo, parent.Delegation.NotBefore)
	}
	if a.NotBefore != nil {
		d.NotBefore = int64(*a.NotBefore)
	}
	for i, s := range a.Actions {
		d.Actions[i] = encText(s)
	}
	for i, s := range a.Resources {
		d.Resources[i] = encText(s)
	}
	if a.Limit != nil {
		perTx, err := apexToLovelace(a.Limit.PerTx)
		if err != nil {
			return Datum{}, err
		}
		total, err := apexToLovelace(a.Limit.Total)
		if err != nil {
			return Datum{}, err
		}
		d.Value = &ValueLimit{PerTx: perTx, Total: total, PeriodMS: int64(a.Limit.PeriodMS)}
	}
	if issues := Problems(d); len(issues) != 0 {
		return Datum{}, fmt.Errorf("The delegation breaks the rules of Part 2 Sections 5.1 and 5.2. %s The builder found: %s.", chainRefuses("Delegate", "valid_delegation"), strings.Join(issues, "; "))
	}
	if parent != nil {
		if issues := narrowingProblems(d, parent.Delegation); len(issues) != 0 {
			return Datum{}, fmt.Errorf("The sub-delegation is wider than its parent %s (Part 2 Section 5.2). %s The builder found: %s.", parent.ID, chainRefuses("Delegate", "sub_authorised: the child is inside its parent"), strings.Join(issues, "; "))
		}
	}
	return d, nil
}

func chainRefuses(action, rule string) string {
	return fmt.Sprintf("The delegation contract refuses the same transaction on chain (%s: %s).", action, rule)
}

func requireActive(r identity.Record, records map[string]identity.Record, lo, hi int64, who string) error {
	status, err := identity.Effective(r, records, lo, hi)
	if err != nil {
		return err
	}
	if status != "Active" {
		return fmt.Errorf("%s is %s; it must be Active (Part 2 Section 5.2). %s", who, status, chainRefuses("Delegate", "the delegator and the delegate are Active"))
	}
	return nil
}

func delegationKeys(r identity.Record) []string {
	var keys []string
	for _, k := range r.Keys {
		if identity.KeyHasPurpose(k, purposeDelegation) {
			keys = append(keys, identity.KeyHash(k.Key))
		}
	}
	return keys
}

func keysText(keys []string, empty string) string {
	const shown = 4
	if len(keys) == 0 {
		return empty
	}
	if len(keys) <= shown {
		return strings.Join(keys, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(keys[:shown], ", "), len(keys)-shown)
}

func reference(ctx context.Context, c *provider.Client, d *deployment.Deployment) (common.Utxo, error) {
	us, err := c.ByRef(ctx, []string{d.DelegationRef})
	if err != nil {
		return common.Utxo{}, err
	}
	if len(us) != 1 || ledger.Ref(us[0]) != d.DelegationRef {
		return common.Utxo{}, fmt.Errorf("The delegation reference script %s (%s) is not an unspent output on the node.", d.DelegationRef, refEnv)
	}
	u := us[0]
	s := u.Output.ScriptRef()
	if s == nil {
		return common.Utxo{}, fmt.Errorf("The delegation reference script %s (%s) holds no script.", d.DelegationRef, refEnv)
	}
	if hash := s.Hash().String(); hash != d.DelegationHash {
		return common.Utxo{}, fmt.Errorf("The delegation reference script %s (%s) holds script %s, not %s.", d.DelegationRef, refEnv, hash, d.DelegationHash)
	}
	return u, nil
}

func openBuild(ctx context.Context, c *provider.Client, d *deployment.Deployment, a buildArgs, now int64) (*ledger.Chain, common.Blake2b224, int64, int64, error) {
	var wallet common.Blake2b224
	if d.DelegationRef == "" {
		return nil, wallet, 0, 0, fmt.Errorf("%s is not set: it names the UTxO that holds the delegation reference script, a value published with the deployment.", refEnv)
	}
	chain, err := ledger.Open(ctx, c, a.ChangeAddress)
	if err != nil {
		return nil, wallet, 0, 0, err
	}
	wallet, err = chain.WalletKey()
	if err != nil {
		return nil, wallet, 0, 0, err
	}
	if err := chain.CheckCollateral(); err != nil {
		return nil, wallet, 0, 0, err
	}
	now, err = chain.ReadyTime(now)
	if err != nil {
		return nil, wallet, 0, 0, err
	}
	lo, hi, err := ledger.WindowAt(now, int(a.ValidMinutes))
	if err != nil {
		return nil, wallet, 0, 0, err
	}
	return chain, wallet, lo, hi, nil
}

func wireDatum(v p.Data) (common.Datum, error) {
	raw, err := p.Encode(v)
	if err != nil {
		return common.Datum{}, err
	}
	d := common.Datum{Data: v}
	d.SetCbor(raw)
	return d, nil
}

func finishBuild(tx *ledger.Tx, chain *ledger.Chain, lo, hi int64, signers ledger.Signers) (ledger.Build, error) {
	if err := chain.Window(tx, lo, hi); err != nil {
		return ledger.Build{}, err
	}
	for _, s := range signers {
		var hash common.Blake2b224
		if err := hash.UnmarshalText([]byte(s.KeyHash)); err != nil {
			return ledger.Build{}, err
		}
		tx.AddRequiredSigner(hash)
	}
	return ledger.Finish(tx, 0)
}

func addRecordRefs(refs []common.Utxo, records []identity.Entry) []common.Utxo {
	for _, r := range records {
		refs = append(refs, r.UTxO)
	}
	return refs
}

func buildDelegate(ctx context.Context, c *provider.Client, d *deployment.Deployment, a delegateArgs, now int64) (string, error) {
	delegator, signer, err := a.delegatorInput()
	if err != nil {
		return "", err
	}
	delegateID, err := ledger.Identifier(a.Delegate)
	if err != nil {
		return "", err
	}
	chain, wallet, lo, hi, err := openBuild(ctx, c, d, a.buildArgs, now)
	if err != nil {
		return "", err
	}
	ref, err := reference(ctx, c, d)
	if err != nil {
		return "", err
	}
	refs := []common.Utxo{ref}
	var signers ledger.Signers
	var parent *Entry
	if a.Parent != "" {
		links, gap, err := ChainToGap(ctx, c, d, a.Parent)
		if err != nil {
			return "", err
		}
		if gap != nil {
			return "", &ReadRefusal{Reason: gap.Reason}
		}
		parent = &links[0]
		id, key := parent.Delegation.Delegate, parent.Delegation.DelegateKey
		if delegator.Type != "" && (delegator.Type != agent || delegator.ID != id) {
			return "", fmt.Errorf("The delegator of a sub-delegation is the delegate of its parent: %s for the parent %s (Part 2 Section 5.2). %s", did(id), parent.ID, chainRefuses("Delegate", "the delegator of a sub-delegation is the delegate of its parent"))
		}
		if parent.Delegation.Remaining < 1 {
			return "", fmt.Errorf("The parent delegation %s allows no further hop (remaining 0), so it cannot have a sub-delegation. %s", parent.ID, chainRefuses("Delegate", "the parent has remaining of at least 1"))
		}
		records, err := ChainRecords(ctx, c, d, links, true)
		if err != nil {
			return "", err
		}
		byID := identity.ByID(records)
		r := byID[id]
		if err := requireActive(r, byID, lo, hi, "The delegator "+did(id)); err != nil {
			return "", err
		}
		if !identity.ActiveKey(r, key, purposeDelegation) {
			return "", fmt.Errorf("%s no longer lists the delegate key %s of the parent delegation %s with the delegation purpose, so that key cannot sign a sub-delegation (Part 2 Section 5.2). %s", did(id), key, parent.ID, chainRefuses("Delegate", "active_key: the delegator lists the delegate key of the parent"))
		}
		delegator = Delegator{Type: agent, ID: id}
		signers.Add(key, fmt.Sprintf("delegate key of the parent delegation %s (%s)", parent.ID, did(id)))
		for _, link := range links {
			refs = append(refs, link.UTxO)
		}
		refs = addRecordRefs(refs, records)
	} else if delegator.Type == principalKey {
		signers.Add(delegator.Hash, "principal key (delegator)")
	} else {
		records, err := identity.WithAncestors(ctx, c, d, delegator.ID, "record of the delegator")
		if err != nil {
			return "", err
		}
		r := records[0].Record
		who := did(delegator.ID)
		if err := requireActive(r, identity.ByID(records), lo, hi, "The delegator "+who); err != nil {
			return "", err
		}
		controller := identity.KeyHash(r.Controller)
		switch {
		case signer == "controller" || signer == controller:
			signers.Add(controller, "controller of the delegator "+who)
		case identity.ActiveKey(r, signer, purposeDelegation):
			signers.Add(signer, "delegation key of the delegator "+who)
		default:
			return "", fmt.Errorf("%s is neither the controller of %s nor a key that it lists with the delegation purpose. One of them signs for an agent delegator (Part 2 Section 5.2). %s Its delegation keys: %s.", signer, who, chainRefuses("Delegate", "the controller of the delegator, or a key that it lists with the delegation purpose, signs"), keysText(delegationKeys(r), "none"))
		}
		refs = addRecordRefs(refs, records)
	}

	v, err := a.planDatum(delegator, delegateID, parent, lo)
	if err != nil {
		return "", err
	}
	records, err := identity.WithAncestors(ctx, c, d, v.Delegate, "record of the delegate")
	if err != nil {
		return "", err
	}
	r := records[0].Record
	who := did(v.Delegate)
	if err := requireActive(r, identity.ByID(records), lo, hi, "The delegate "+who); err != nil {
		return "", err
	}
	if !identity.ActiveKey(r, v.DelegateKey, purposeDelegation) {
		return "", fmt.Errorf("%s does not list the key %s with the delegation purpose (active_key, Part 2 Section 5.2). %s Its delegation keys: %s.", who, v.DelegateKey, chainRefuses("Delegate", "active_key: the delegate lists the delegate key"), keysText(delegationKeys(r), "none"))
	}
	keys := delegationKeys(r)
	used, err := liveKeys(ctx, c, d, keys)
	if err != nil {
		return "", err
	}
	if id, reused := used[v.DelegateKey]; reused {
		free := keys[:0]
		for _, k := range keys {
			if _, ok := used[k]; !ok {
				free = append(free, k)
			}
		}
		return "", fmt.Errorf("The live delegation %s already uses the delegate key %s: each delegation needs a fresh key (Part 2 Section 5.2). The builder refuses this. The delegation contract does not enforce fresh keys; the builder, the gateway and the SDKs do. Free delegation keys of %s: %s.", id, v.DelegateKey, who, keysText(free, "none; list another key with the delegation purpose, or undelegate first"))
	}
	chain.Refs = ledger.Dedup(addRecordRefs(refs, records))
	signers.Add(v.DelegateKey, "delegate key ("+who+")")

	seed, err := ledger.Seed(chain.Wallet)
	if err != nil {
		return "", err
	}
	id, seedRef := ledger.IdentifierFromSeed(seed), ledger.Ref(seed)
	seedData, err := p.OutRef(seedRef)
	if err != nil {
		return "", err
	}
	mint, err := wireDatum(p.Constr(0, seedData))
	if err != nil {
		return "", err
	}
	datum, err := wireDatum(datumData(v))
	if err != nil {
		return "", err
	}
	address, err := common.NewAddress(d.DelegationAddress)
	if err != nil {
		return "", err
	}
	tx, err := chain.NewTx()
	if err != nil {
		return "", err
	}
	unit := apollo.NewUnit(d.DelegationHash, id, 1)
	tx.AddSeed(seed)
	tx.Issue(unit, mint)
	tx.PayToContract(address, &datum, 0, unit) // Apollo sets this output's ledger minimum.
	built, err := finishBuild(tx, chain, lo, hi, signers)
	if err != nil {
		return "", err
	}
	index, amount, err := outputOf(built.CBOR, d.DelegationAddress, unit)
	if err != nil {
		return "", err
	}
	signers.Add(wallet.String(), ledger.WalletRole)
	return delegateText(d.DelegationAddress, id, seedRef, v, index, amount, built, lo, hi, signers)
}

func outputOf(cborHex, addr string, unit apollo.Unit) (int, int64, error) {
	wire, err := hex.DecodeString(cborHex)
	if err != nil {
		return 0, 0, err
	}
	tx, err := conway.NewConwayTransactionFromCbor(wire)
	if err != nil {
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
	for i, out := range tx.Outputs() {
		assets := out.Assets()
		if assets == nil || out.Address().String() != addr {
			continue
		}
		if q := assets.Asset(policy, name); q != nil && q.IsInt64() && q.Int64() == 1 {
			return i, out.Amount().Int64(), nil
		}
	}
	return 0, 0, errors.New("The built transaction has no output that holds the record token; nothing is returned.")
}

type authority struct {
	keyHash, role string
	record        *identity.Entry
}

func authorityFor(ctx context.Context, c *provider.Client, d *deployment.Deployment, link Entry, signer string) (authority, string, error) {
	v := link.Delegation.Delegator
	if v.Type == principalKey {
		if signer == "" || signer == v.Hash {
			return authority{keyHash: v.Hash, role: "principal key, delegator of " + link.ID}, "", nil
		}
		return authority{}, fmt.Sprintf("the principal key %s (delegator of %s)", v.Hash, link.ID), nil
	}
	record, err := identity.Find(ctx, c, d, v.ID)
	if err != nil {
		return authority{}, "", err
	}
	who := did(v.ID)
	if record == nil {
		return authority{}, fmt.Sprintf("nobody for %s (delegator of %s): its record is missing", who, link.ID), nil
	}
	controller := identity.KeyHash(record.Record.Controller)
	if signer == "" || signer == controller {
		return authority{controller, "controller of " + who + ", delegator of " + link.ID, record}, "", nil
	}
	if identity.ActiveKey(record.Record, signer, purposeDelegation) {
		return authority{signer, "delegation key of " + who + ", delegator of " + link.ID, record}, "", nil
	}
	whoCan := "the controller " + controller
	if keys := delegationKeys(record.Record); len(keys) != 0 {
		whoCan += " or a delegation key (" + strings.Join(keys, ", ") + ")"
	}
	return authority{}, fmt.Sprintf("%s of %s (delegator of %s)", whoCan, who, link.ID), nil
}

func buildUndelegate(ctx context.Context, c *provider.Client, d *deployment.Deployment, a undelegateArgs, now int64) (string, error) {
	chain, wallet, lo, hi, err := openBuild(ctx, c, d, a.buildArgs, now)
	if err != nil {
		return "", err
	}
	id := strings.ToLower(a.Delegation)
	target, err := Find(ctx, c, d, id)
	if err != nil {
		return "", err
	}
	if target == nil {
		return "", fmt.Errorf("No live delegation %s at %s: it does not exist, has been undelegated, or is not confirmed yet.", id, d.DelegationAddress)
	}
	signer := keyRef(a.Signer)
	link := target
	var refs []common.Utxo
	var refusal []string
	for i := range maxDepth {
		found, why, err := authorityFor(ctx, c, d, *link, signer)
		if err != nil {
			return "", err
		}
		if why == "" {
			return finishUndelegate(ctx, c, d, chain, wallet, target, found, refs, i, lo, hi)
		}
		refusal = append(refusal, why)
		if signer == "" || link.Delegation.Parent == "" || i+1 == maxDepth {
			break
		}
		parentID := link.Delegation.Parent
		link, err = Find(ctx, c, d, parentID)
		if err != nil {
			return "", err
		}
		if link == nil {
			refusal = append(refusal, "nobody above: the parent delegation "+parentID+" no longer exists")
			break
		}
		refs = append(refs, link.UTxO)
	}
	const rule = "the delegator of the delegation, or of an ancestor, signs"
	if signer == "" {
		return "", fmt.Errorf("Nobody can sign for the delegator of %s. %s Who can sign: %s.", id, chainRefuses("Undelegate", rule), strings.Join(refusal, "; "))
	}
	return "", fmt.Errorf("The key %s is not a delegator's key of %s or of an ancestor, so it cannot undelegate (Part 2 Section 5.2). %s Who can sign: %s.", signer, id, chainRefuses("Undelegate", rule), strings.Join(refusal, "; "))
}

func finishUndelegate(ctx context.Context, c *provider.Client, d *deployment.Deployment, chain *ledger.Chain, wallet common.Blake2b224, target *Entry, found authority, ancestors []common.Utxo, level int, lo, hi int64) (string, error) {
	ref, err := reference(ctx, c, d)
	if err != nil {
		return "", err
	}
	refs := append([]common.Utxo{ref}, ancestors...)
	if found.record != nil {
		refs = append(refs, found.record.UTxO)
	}
	chain.Refs = ledger.Dedup(refs)
	tx, err := chain.NewTx()
	if err != nil {
		return "", err
	}
	r, err := wireDatum(p.Constr(1))
	if err != nil {
		return "", err
	}
	tx.Spend(target.UTxO, r)
	tx.Issue(apollo.NewUnit(d.DelegationHash, target.ID, -1), r)
	var signers ledger.Signers
	signers.Add(found.keyHash, found.role)
	built, err := finishBuild(tx, chain, lo, hi, signers)
	if err != nil {
		return "", err
	}
	signers.Add(wallet.String(), ledger.WalletRole)
	return undelegateText(target, found.role, level, built, lo, hi, signers)
}
