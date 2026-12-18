package governance

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/babbage"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

type buildArgs struct {
	ChangeAddress     string     `json:"changeAddress"`
	AgentDID          string     `json:"agentDid"`
	CredentialKeyHash *string    `json:"credentialKeyHash"`
	Stake             float64    `json:"stakeApex"`
	ValidMinutes      float64    `json:"validMinutes"`
	ProposalType      string     `json:"proposalType"`
	TypeParams        typeParams `json:"typeParams"`
	Priority          string     `json:"priority"`
	ProposalDocument  string     `json:"proposalDocument"`
	ProposalHash      *string    `json:"proposalHash"`
	CritiqueType      string     `json:"critiqueType"`
	CritiqueDocument  string     `json:"critiqueDocument"`
	CritiqueHash      *string    `json:"critiqueHash"`
	StorageURI        *string    `json:"storageUri"`
	ProposalTxHash    string     `json:"proposalTxHash"`
	ProposalIndex     float64    `json:"proposalOutputIndex"`
	LockTxHash        string     `json:"lockTxHash"`
	LockIndex         float64    `json:"lockOutputIndex"`
}

type positionKind struct {
	name, title, role, suffix string
	minimum                   int64
	spend, mint               scriptID
}

var (
	proposalKind = positionKind{"proposal", "Proposal", "proposer", "proposal", 25, proposalSpend, proposalMint}
	critiqueKind = positionKind{"critique", "Critique", "critic", "critique", 10, critiqueSpend, critiqueMint}
	endorseKind  = positionKind{"endorsement", "Endorsement", "endorser", "endorse", 5, endorsementSpend, critiqueMint}
)

func (k positionKind) address(g *govDeployment) string {
	switch k.spend {
	case proposalSpend:
		return g.proposal
	case critiqueSpend:
		return g.critique
	default:
		return g.endorsement
	}
}

type builder struct {
	ctx         context.Context
	c           *provider.Client
	i           *deployment.Deployment
	g           *govDeployment
	filebase    filebase
	chain       *ledger.Chain
	from, until int64
	wallet, id  string
}

func (b *builder) open(address string) error {
	var err error
	b.chain, err = ledger.Open(b.ctx, b.c, address)
	return err
}

func (b *builder) start(args buildArgs, now int64, spend bool) error {
	now, err := b.chain.ReadyTime(now)
	if err != nil {
		return err
	}
	b.from, b.until, err = ledger.WindowAt(now, int(args.ValidMinutes))
	if err != nil {
		return err
	}
	key, err := b.chain.WalletKey()
	if err != nil {
		return err
	}
	b.wallet = key.String()
	if spend {
		if err := b.chain.CheckCollateral(); err != nil {
			return err
		}
	}
	b.id, err = ledger.Identifier(args.AgentDID)
	return err
}

func (b *builder) tx(refs []common.Utxo) (*ledger.Tx, error) {
	if len(refs) > 0 {
		b.chain.Refs = ledger.Dedup(refs)
	}
	tx, err := b.chain.NewTx()
	if err != nil {
		return nil, err
	}
	if err := b.chain.Window(tx, b.from, b.until); err != nil {
		return nil, err
	}
	return tx, nil
}

type agent struct {
	id, role  string
	key       common.Blake2b224
	record    identity.Entry
	ancestors []identity.Entry
}

func (a agent) refs(dst []common.Utxo) []common.Utxo {
	dst = append(dst, a.record.UTxO)
	for _, ancestor := range a.ancestors {
		dst = append(dst, ancestor.UTxO)
	}
	return dst
}

func (b *builder) activeAgent(hash, who string) (agent, error) {
	if !validHex(hash, 28) {
		return agent{}, fmt.Errorf("The credential key hash must be 56 hex characters, got %.80q.", hash)
	}
	hash = strings.ToLower(hash)
	record, err := identity.Require(b.ctx, b.c, b.i, b.id, "identity record of the "+who)
	if err != nil {
		return agent{}, err
	}
	ancestors, err := identity.Ancestors(b.ctx, b.c, b.i, record.Record)
	if err != nil {
		return agent{}, err
	}
	status, err := identity.Effective(record.Record, identity.ByID(ancestors), b.from, b.until)
	if err != nil {
		return agent{}, err
	}
	name := did(b.id)
	if status != "Active" {
		return agent{}, fmt.Errorf("The %s %s is %s over the validity window; Module-6 accepts an agent only while its effective status is Active (Part 2 Section 7).", who, name, status)
	}
	var role string
	if hash == identity.KeyHash(record.Record.Controller) {
		role = "controller key of " + name
	} else if identity.ActiveKey(record.Record, hash, identity.PurposeTransaction) {
		role = "listed transaction key of " + name
	} else {
		return agent{}, fmt.Errorf("The key hash %s is not a declared credential of %s: Module-6 takes the controller key or a listed Ed25519 key with the transaction purpose (Part 2 Section 7). Pass credentialKeyHash, or list the key with vector_build_identity_update.", hash, name)
	}
	return agent{b.id, role, parseHash(hash), record, ancestors}, nil
}

func (b *builder) activeLockAgent(k positionKind, id string, credential credential) (agent, error) {
	if id != b.id {
		return agent{}, fmt.Errorf("%s DID mismatch: the lock belongs to %s, not %s.", strings.ToUpper(k.role[:1])+k.role[1:], did(id), did(b.id))
	}
	if credential.script {
		return agent{}, fmt.Errorf("The %s credential of the lock is a script credential; Module-6 accepts only a verification key (the controller key or a listed transaction key).", k.role)
	}
	return b.activeAgent(credential.hash, k.role)
}

func (b *builder) proposerRecord(proposal proposalDatum) (identity.Entry, error) {
	record, err := identity.Find(b.ctx, b.c, b.i, proposal.proposer)
	if err != nil {
		return identity.Entry{}, err
	}
	if record == nil {
		return identity.Entry{}, fmt.Errorf("No identity record of the proposer %s: the rule of different parties reads it (Part 2 Section 7).", did(proposal.proposer))
	}
	return *record, nil
}

func (b *builder) govRecords() (params common.Utxo, cross common.Utxo, rules parameters, err error) {
	params, rules, err = b.g.findParams(b.ctx, b.c)
	if err == nil {
		cross, err = b.g.findCrossRefs(b.ctx, b.c)
	}
	return
}

func (b *builder) scriptRefs(k positionKind, a agent, params, cross common.Utxo) ([]common.Utxo, error) {
	if err := b.g.requireRefs(k.spend, k.mint); err != nil {
		return nil, err
	}
	refs := make([]common.Utxo, 0, len(a.ancestors)+7)
	for _, id := range [...]scriptID{k.spend, k.mint} {
		u, err := b.g.reference(b.ctx, b.c, id)
		if err != nil {
			return nil, err
		}
		refs = append(refs, u)
	}
	return append(a.refs(refs), params, cross), nil
}

type lockBuild struct {
	ledger.Build
	a                      agent
	address                string
	index                  int
	stake, amount          int64
	doc                    document
	target                 proposalTarget
	priority, critiqueType string
	review                 int64
	first                  bool
}

func (b *builder) buildLock(k positionKind, args buildArgs, now int64) (lockBuild, error) {
	if err := b.open(args.ChangeAddress); err != nil {
		return lockBuild{}, err
	}
	stake, err := stakeLovelace(args.Stake, k.minimum, k.title)
	if err != nil {
		return lockBuild{}, err
	}
	r := lockBuild{address: k.address(b.g), stake: stake}
	var kind proposalType
	switch k.spend {
	case proposalSpend:
		kind, err = typeFrom(args.ProposalType, args.TypeParams)
		if err != nil {
			return lockBuild{}, err
		}
		r.doc, err = draftDocument(k.name, args.ProposalDocument, args.ProposalHash, args.StorageURI)
	case critiqueSpend:
		r.doc, err = draftDocument(k.name, args.CritiqueDocument, args.CritiqueHash, args.StorageURI)
	}
	if err != nil {
		return lockBuild{}, err
	}
	if err := b.start(args, now, false); err != nil {
		return lockBuild{}, err
	}
	hash := b.wallet
	if args.CredentialKeyHash != nil {
		hash = *args.CredentialKeyHash
	}
	r.a, err = b.activeAgent(hash, k.role)
	if err != nil {
		return lockBuild{}, err
	}
	if k.spend != proposalSpend {
		r.target, err = b.g.resolveProposal(b.ctx, b.c, outputRef{strings.ToLower(trim(args.ProposalTxHash)), int64(args.ProposalIndex)}, false)
		if err != nil {
			return lockBuild{}, err
		}
	}
	_, _, rules, err := b.govRecords()
	if err != nil {
		return lockBuild{}, err
	}
	var datum p.Data
	cred := credential{hash: r.a.key.String()}
	switch k.spend {
	case proposalSpend:
		list, err := b.g.activity(b.ctx, b.c)
		if err != nil {
			return lockBuild{}, err
		}
		node := list.nodes[b.id]
		if node == nil {
			if _, err := list.predecessor(b.id); err != nil {
				return lockBuild{}, err
			}
		}
		if problem := rateProblem(node, rules, b.from); problem != "" {
			return lockBuild{}, fmt.Errorf("The proposal would break the rate limit: %s.", problem)
		}
		d := proposalDatum{proposer: b.id, credential: cred, hash: r.doc.hash, uri: utf8Hex(r.doc.uri), kind: kind,
			stake: stake, at: b.from, review: standardReview, emergency: args.Priority == "Emergency", state: "Open"}
		if d.emergency {
			n := rules[emergencyWindow]
			if !n.IsInt64() || n.Int64() > maxSafeInteger || n.Sign() < 0 {
				return lockBuild{}, errors.New("review_window: expected a whole number")
			}
			d.review = n.Int64()
		}
		if err := refuse(k.name, proposalProblems(d, rules)); err != nil {
			return lockBuild{}, err
		}
		r.priority, r.review, r.first = d.priority(), d.review, node == nil
		return b.payLock(k, r, func(doc document) p.Data {
			if doc.cid != "" {
				d.hash, d.uri = doc.hash, utf8Hex(doc.uri)
			}
			return d.data()
		})
	case critiqueSpend:
		d := critiqueDatum{critic: b.id, credential: cred, proposal: r.target.seed, hash: r.doc.hash, kind: args.CritiqueType, stake: stake, at: b.from}
		problems := critiqueProblems(d, r.target.d, rules)
		if d.kind != "Amendment" {
			proposer, err := b.proposerRecord(r.target.d)
			if err != nil {
				return lockBuild{}, err
			}
			problems = distinctPartyProblems(problems, b.id, r.a.record.Record, cred, r.target.d, proposer.Record)
		}
		if err := refuse(k.name, problems); err != nil {
			return lockBuild{}, err
		}
		r.critiqueType = d.kind
		return b.payLock(k, r, func(doc document) p.Data {
			d.hash, d.uri = doc.hash, utf8Hex(doc.uri)
			if d.kind == "Amendment" {
				d.suggested = doc.hash
			}
			return d.data()
		})
	default:
		d := endorsementDatum{endorser: b.id, credential: cred, proposal: r.target.seed, stake: stake, at: b.from}
		proposer, err := b.proposerRecord(r.target.d)
		if err != nil {
			return lockBuild{}, err
		}
		problems := distinctPartyProblems(endorsementProblems(d, r.target.d, rules), b.id, r.a.record.Record, cred, r.target.d, proposer.Record)
		if err := refuse(k.name, problems); err != nil {
			return lockBuild{}, err
		}
		datum = d.data()
	}
	return b.payLock(k, r, func(document) p.Data { return datum })
}

func (b *builder) payLock(k positionKind, r lockBuild, datum func(document) p.Data) (lockBuild, error) {
	tx, err := b.tx(nil)
	if err != nil {
		return lockBuild{}, err
	}
	r.doc, err = b.filebase.publish(b.ctx, k.name, r.doc)
	if err != nil {
		return lockBuild{}, err
	}
	address, err := common.NewAddress(r.address)
	if err != nil {
		return lockBuild{}, err
	}
	pay := &apollo.Payment{Receiver: address, Lovelace: r.stake + positionDeposit}
	raw, err := inlinePayment(pay, datum(r.doc))
	if err != nil {
		return lockBuild{}, err
	}
	tx.AddPayment(pay)
	r.Build, err = ledger.Finish(tx, 0)
	if err != nil {
		return lockBuild{}, err
	}
	index, out, err := builtOutput(r.Build, "lock output", func(out common.TransactionOutput) bool {
		d := out.Datum()
		return d != nil && bytes.Equal(d.Cbor(), raw) && out.Address().String() == r.address
	})
	if err != nil {
		return lockBuild{}, err
	}
	r.index, r.amount = index, out.Amount().Int64()
	return r, nil
}

type creationBuild struct {
	ledger.Build
	a                                       agent
	seed                                    outputRef
	position, token, proposal, critiqueType string
	activityToken                           string
	inserted                                bool
	predecessor                             string
	active                                  int64
}

func (b *builder) buildSpend(k positionKind, args buildArgs, now int64) (creationBuild, error) {
	if err := b.open(args.ChangeAddress); err != nil {
		return creationBuild{}, err
	}
	if err := b.start(args, now, true); err != nil {
		return creationBuild{}, err
	}
	ref := outputRef{strings.ToLower(trim(args.LockTxHash)), int64(args.LockIndex)}
	lock, err := b.readLock(k, ref)
	if err != nil {
		return creationBuild{}, err
	}
	switch k.spend {
	case proposalSpend:
		return b.submitProposal(k, ref, lock)
	case critiqueSpend:
		return b.createCritique(k, ref, lock)
	default:
		return b.createEndorsement(k, lock)
	}
}

func (b *builder) readLock(k positionKind, ref outputRef) (common.Utxo, error) {
	address := k.address(b.g)
	if ref.index <= math.MaxUint32 {
		outputs, err := b.c.ByRef(b.ctx, []string{ref.String()})
		if err != nil {
			return common.Utxo{}, err
		}
		for _, u := range outputs {
			if int64(u.Id.Index()) != ref.index || u.Id.Id().String() != ref.hash {
				continue
			}
			if got := u.Output.Address().String(); got != address {
				return common.Utxo{}, fmt.Errorf("%s is not at the %s validator address %s (found %s): pass the lock transaction that step 1 returned.", ref, k.name, address, got)
			}
			if inlineDatum(u) == nil {
				return common.Utxo{}, fmt.Errorf("%s has no inline datum: the lock transaction may be malformed.", ref)
			}
			if u.Output.Assets() != nil {
				return common.Utxo{}, fmt.Errorf("%s holds tokens: it is not a %s lock (a created %s holds its token).", ref, k.name, k.name)
			}
			return u, nil
		}
	}
	return common.Utxo{}, fmt.Errorf("The %s lock %s is not an unspent output: has the lock transaction confirmed? Run vector_await_transaction { txHash } first. A lock that step 2 has spent is gone too.", k.name, ref)
}

func lockDatumError(k positionKind, lock common.Utxo, err error) error {
	return fmt.Errorf("The datum of %s is not a %s datum: %w", ledger.Ref(lock), k.name, err)
}

func (b *builder) submitProposal(k positionKind, seed outputRef, lock common.Utxo) (creationBuild, error) {
	d, err := decodeProposal(inlineDatum(lock))
	if err != nil {
		return creationBuild{}, lockDatumError(k, lock, err)
	}
	a, err := b.activeLockAgent(k, d.proposer, d.credential)
	if err != nil {
		return creationBuild{}, err
	}
	params, cross, rules, err := b.govRecords()
	if err != nil {
		return creationBuild{}, err
	}
	d.at = b.from
	if err := refuse(k.name, proposalProblems(d, rules)); err != nil {
		return creationBuild{}, err
	}
	list, err := b.g.activity(b.ctx, b.c)
	if err != nil {
		return creationBuild{}, err
	}
	node := list.nodes[b.id]
	if p := rateProblem(node, rules, b.from); p != "" {
		return creationBuild{}, fmt.Errorf("The submission breaks the rate limit: %s.", p)
	}
	entry := node
	if entry == nil {
		entry, err = list.predecessor(b.id)
		if err != nil {
			return creationBuild{}, err
		}
	}
	refs, err := b.scriptRefs(k, a, params, cross)
	if err != nil {
		return creationBuild{}, err
	}
	tx, err := b.tx(refs)
	if err != nil {
		return creationBuild{}, err
	}
	mintPolicy := b.g.scripts[proposalMint]
	proposalName := refTokenName(proposalPrefix, seed, "")
	activityName := activityTokenName(b.id)
	proposalUnit := apollo.NewUnit(mintPolicy.String(), proposalName, 1)
	activityUnit := apollo.NewUnit(proposalUnit.PolicyId, activityName, 1)
	create := common.Datum{Data: p.Constr(0)} // SubmitProposal, also the mint redeemer.
	tx.Spend(lock, create)
	tx.Spend(entry.u, common.Datum{Data: p.Constr(8)}) // SpendActivity.
	tx.Issue(proposalUnit, create)
	if err := payPosition(tx, lock, proposalUnit, d.data()); err != nil {
		return creationBuild{}, err
	}

	plan, err := nextActivity(node, entry, d.credential, b.id, b.from)
	if err != nil {
		return creationBuild{}, err
	}
	if plan.fresh != nil {
		tx.Issue(activityUnit, create)
		pay := &apollo.Payment{Receiver: lock.Output.Address(), Lovelace: activityDeposit, Units: []apollo.Unit{activityUnit}}
		if err := b.payActivity(tx, pay, *plan.fresh); err != nil {
			return creationBuild{}, err
		}
	}
	coin := entry.u.Output.Amount()
	if !coin.IsUint64() {
		return creationBuild{}, errors.New("The activity entry coin amount is out of range.")
	}
	pay, err := apollo.NewPaymentFromValue(entry.u.Output.Address(), apollo.NewValue(coin.Uint64(), entry.u.Output.Assets()))
	if err != nil {
		return creationBuild{}, err
	}
	if err := b.payActivity(tx, pay, plan.continuing); err != nil {
		return creationBuild{}, err
	}
	built, position, err := finishPosition(tx, a, lock, mintPolicy, proposalName, "proposal")
	if err != nil {
		return creationBuild{}, err
	}
	predecessor := ""
	if node == nil {
		predecessor = "head"
		if entry != list.head {
			predecessor = did(entry.d.agent)
		}
	}
	return creationBuild{Build: built, a: a, seed: seed, position: position, token: proposalName, activityToken: activityName,
		inserted: node == nil, predecessor: predecessor, active: plan.active}, nil
}

type activityChange struct {
	continuing activityDatum
	fresh      *activityDatum
	active     int64
}

func nextActivity(node, entry *activityEntry, cred credential, id string, lo int64) (activityChange, error) {
	next := activityChange{continuing: entry.d, active: 1}
	if node != nil {
		if node.d.count == maxSafeInteger {
			return activityChange{}, errors.New("active_proposal_count: expected a whole number")
		}
		next.active = node.d.count + 1
		next.continuing.count, next.continuing.last = next.active, lo
	} else {
		next.fresh = &activityDatum{agent: id, next: entry.d.next, credential: cred, count: 1, last: lo}
		next.continuing.next = id
	}
	return next, nil
}

func (b *builder) createCritique(k positionKind, lockRef outputRef, lock common.Utxo) (creationBuild, error) {
	d, err := decodeCritique(inlineDatum(lock))
	if err != nil {
		return creationBuild{}, lockDatumError(k, lock, err)
	}
	a, err := b.activeLockAgent(k, d.critic, d.credential)
	if err != nil {
		return creationBuild{}, err
	}
	params, cross, rules, err := b.govRecords()
	if err != nil {
		return creationBuild{}, err
	}
	target, err := b.g.resolveProposal(b.ctx, b.c, d.proposal, true)
	if err != nil {
		return creationBuild{}, err
	}
	d.at = b.from
	problems := critiqueProblems(d, target.d, rules)
	var proposer common.Utxo
	if d.kind != "Amendment" {
		record, err := b.proposerRecord(target.d)
		if err != nil {
			return creationBuild{}, err
		}
		problems = distinctPartyProblems(problems, b.id, a.record.Record, d.credential, target.d, record.Record)
		proposer = record.UTxO
	}
	if err := refuse(k.name, problems); err != nil {
		return creationBuild{}, err
	}
	r, err := b.createRelated(k, a, lock, params, cross, proposer, target, refTokenName(critiquePrefix, lockRef, ""), d.data())
	r.critiqueType = d.kind
	return r, err
}

func (b *builder) createEndorsement(k positionKind, lock common.Utxo) (creationBuild, error) {
	d, err := decodeEndorsement(inlineDatum(lock))
	if err != nil {
		return creationBuild{}, lockDatumError(k, lock, err)
	}
	a, err := b.activeLockAgent(k, d.endorser, d.credential)
	if err != nil {
		return creationBuild{}, err
	}
	params, cross, rules, err := b.govRecords()
	if err != nil {
		return creationBuild{}, err
	}
	target, err := b.g.resolveProposal(b.ctx, b.c, d.proposal, true)
	if err != nil {
		return creationBuild{}, err
	}
	proposer, err := b.proposerRecord(target.d)
	if err != nil {
		return creationBuild{}, err
	}
	d.at = b.from
	problems := distinctPartyProblems(endorsementProblems(d, target.d, rules), b.id, a.record.Record, d.credential, target.d, proposer.Record)
	if err := refuse(k.name, problems); err != nil {
		return creationBuild{}, err
	}
	return b.createRelated(k, a, lock, params, cross, proposer.UTxO, target, refTokenName(endorsePrefix, d.proposal, d.endorser), d.data())
}

func (b *builder) createRelated(k positionKind, a agent, lock, params, cross, proposer common.Utxo, target proposalTarget, token string, datum p.Data) (creationBuild, error) {
	refs, err := b.scriptRefs(k, a, params, cross)
	if err != nil {
		return creationBuild{}, err
	}
	refs = append(refs, target.u)
	if proposer.Output != nil {
		refs = append(refs, proposer)
	}
	tx, err := b.tx(refs)
	if err != nil {
		return creationBuild{}, err
	}
	policy := b.g.scripts[critiqueMint]
	unit := apollo.NewUnit(policy.String(), token, 1)
	create := common.Datum{Data: p.Constr(0)} // MintCritiqueToken or MintEndorsementToken.
	tx.Spend(lock, create)
	tx.Issue(unit, create)
	if err := payPosition(tx, lock, unit, datum); err != nil {
		return creationBuild{}, err
	}
	built, position, err := finishPosition(tx, a, lock, policy, token, k.role)
	if err != nil {
		return creationBuild{}, err
	}
	return creationBuild{Build: built, a: a, seed: target.seed, position: position, token: token, proposal: ledger.Ref(target.u)}, nil
}

func inlinePayment(pay *apollo.Payment, value p.Data) ([]byte, error) {
	raw, err := p.Encode(value)
	if err != nil {
		return nil, err
	}
	pay.Datum = &common.Datum{Data: value}
	pay.Datum.SetCbor(raw)
	pay.IsInline = true
	return raw, nil
}

func payPosition(tx *ledger.Tx, lock common.Utxo, unit apollo.Unit, datum p.Data) error {
	coin := lock.Output.Amount()
	if !coin.IsInt64() {
		return errors.New("The lock coin amount is out of range.")
	}
	pay := &apollo.Payment{Receiver: lock.Output.Address(), Lovelace: coin.Int64(), Units: []apollo.Unit{unit}}
	if _, err := inlinePayment(pay, datum); err != nil {
		return err
	}
	tx.AddPayment(pay)
	return nil
}

func (b *builder) payActivity(tx *ledger.Tx, pay *apollo.Payment, d activityDatum) error {
	if _, err := inlinePayment(pay, d.data()); err != nil {
		return err
	}
	// Size the coin at nine CBOR bytes, as the TS builder does. This keeps
	// all old assets and at least the amount of coin in the prior entry.
	amount := pay.Lovelace
	pay.Lovelace = 18_000_000_000_000_000
	out, err := pay.ToTxOut()
	if err != nil {
		return err
	}
	minimum, err := apollo.MinLovelacePostAlonzo(out.(*babbage.BabbageTransactionOutput), b.chain.Params.CoinsPerUtxoByteValue())
	if err != nil {
		return err
	}
	pay.Lovelace = max(minimum, amount)
	tx.AddPayment(pay)
	return nil
}

func finishPosition(tx *ledger.Tx, a agent, lock common.Utxo, policy common.Blake2b224, token, what string) (ledger.Build, string, error) {
	tx.AddRequiredSigner(a.key)
	built, err := ledger.Finish(tx, 0)
	if err != nil {
		return ledger.Build{}, "", err
	}
	name, _ := hex.DecodeString(token)
	address := lock.Output.Address().String()
	index, _, err := builtOutput(built, what+" output", func(out common.TransactionOutput) bool {
		return out.Address().String() == address && one(asset(out, policy, name))
	})
	if err != nil {
		return ledger.Build{}, "", err
	}
	return built, fmt.Sprintf("%s#%d", built.Hash, index), nil
}

func builtOutput(built ledger.Build, what string, matches func(common.TransactionOutput) bool) (int, common.TransactionOutput, error) {
	raw, err := hex.DecodeString(built.CBOR)
	if err != nil {
		return 0, nil, err
	}
	tx, err := conway.NewConwayTransactionFromCbor(raw)
	if err != nil {
		return 0, nil, err
	}
	for i, out := range tx.Outputs() {
		if matches(out) {
			return i, out, nil
		}
	}
	return 0, nil, fmt.Errorf("The built transaction has no %s; nothing is returned.", what)
}
