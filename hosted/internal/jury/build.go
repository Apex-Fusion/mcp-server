package jury

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/babbage"
	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const ownerRole = "juror owner"

type jurySignedIntent struct {
	build   ledger.Build
	lo, hi  int64
	signers ledger.Signers
}

func (r jurySignedIntent) text(title string, facts [][2]string, extra map[string]any, note string) (string, error) {
	return render.BuildText(title, facts, r.build, r.lo, r.hi, r.signers, extra, note)
}

func finishJuryTx(chain *ledger.Chain, tx *ledger.Tx, lo, hi int64, owner, wallet common.Blake2b224) (jurySignedIntent, error) {
	tx.AddRequiredSigner(owner)
	if err := chain.Window(tx, lo, hi); err != nil {
		return jurySignedIntent{}, err
	}
	b, err := ledger.Finish(tx, 0)
	if err != nil {
		return jurySignedIntent{}, err
	}
	var signers ledger.Signers
	signers.Add(owner.String(), ownerRole)
	signers.Add(wallet.String(), ledger.WalletRole)
	return jurySignedIntent{build: b, lo: lo, hi: hi, signers: signers}, nil
}

func openJuryWallet(ctx context.Context, c *provider.Client, change string) (*ledger.Chain, common.Blake2b224, error) {
	chain, err := ledger.Open(ctx, c, change)
	if err != nil {
		return nil, common.Blake2b224{}, err
	}
	key, err := chain.WalletKey()
	if err != nil {
		return nil, key, err
	}
	if module1Collateral(chain.Wallet) == nil {
		return nil, key, errors.New("Collateral required: the wallet must hold one pure AP3X output of at least 5 AP3X. The builder refuses to build without it: the ledger needs collateral for a transaction that runs a script.")
	}
	return chain, key, nil
}

func newJuryTx(ctx context.Context, chain *ledger.Chain, j *JuryDeployment, record *common.Utxo) (*ledger.Tx, common.Address, error) {
	ref, err := readScriptRef(ctx, chain.Node, j.ScriptRefSpec, "jury")
	if err != nil {
		return nil, common.Address{}, err
	}
	chain.Refs = []common.Utxo{ref}
	if record != nil && ledger.Ref(ref) != ledger.Ref(*record) {
		chain.Refs = append(chain.Refs, *record)
	}
	address, err := common.NewAddress(j.Address)
	if err != nil {
		return nil, common.Address{}, err
	}
	tx, err := chain.NewTx()
	return tx, address, err
}

type registerBuild struct {
	jurySignedIntent
	seed, token, owner, promptHash string
	index                          int
	bond, registeredAt, eligibleAt int64
}

func buildJuryRegister(ctx context.Context, c *provider.Client, j *JuryDeployment, change, agent string, prompt []byte, media string, bond int64, now int64, minutes int) (registerBuild, error) {
	var result registerBuild
	metadata, err := documentMetadata(prompt, "juror-prompt", media)
	if err != nil {
		return result, err
	}
	if bond < j.Params.BondMin {
		return result, fmt.Errorf("The bond must be at least %s (bond_min of the jury).", ada(j.Params.BondMin))
	}
	lo, hi, err := ledger.WindowAt(now, minutes)
	if err != nil {
		return result, err
	}
	chain, wallet, err := openJuryWallet(ctx, c, change)
	if err != nil {
		return result, err
	}
	owner := wallet.String()
	records, err := agentRecords(ctx, c, j.Params.IdentityHash, agent, "juror")
	if err != nil {
		return result, err
	}
	if why := identityRefusal(records, owner, lo, hi, true); why != "" {
		return result, fmt.Errorf("The jury would refuse the registration: %s.", why)
	}
	tx, addr, err := newJuryTx(ctx, chain, j, &records[0].UTxO)
	if err != nil {
		return result, err
	}
	seed, err := ledger.Seed(chain.Wallet)
	if err != nil {
		return result, err
	}
	ref := ledger.Ref(seed)
	token, err := seedTokenName(jurorPrefix, ref)
	if err != nil {
		return result, err
	}
	promptHash := documentHash(prompt)
	datum, err := encodeJurorDatum(JurorDatum{Agent: agent, Owner: owner, PromptHash: promptHash, RegisteredAt: hi})
	if err != nil {
		return result, err
	}
	mint, err := (juryMint{action: mintRegister, seed: ref}).datum()
	if err != nil {
		return result, err
	}
	payment := juryPayment(addr, j.Hash, token, bond, &datum)
	if err := payment.EnsureMinUTXO(chain); err != nil {
		return result, err
	}
	// If the largest pure output also serves as collateral, keep it explicitly:
	// Apollo's auto selector excludes inputs already chosen as seeds.
	collateral := module1Collateral(chain.Wallet)
	if collateral.Id.Id() == seed.Id.Id() && collateral.Id.Index() == seed.Id.Index() {
		tx.AddCollateral(*collateral)
	}
	tx.AddInput(seed).AddPayment(payment).SetShelleyMetadata(map[uint64]any{documentLabel: metadata})
	tx.Issue(apollo.NewUnit(j.Hash, token, 1), mint)
	built, err := finishJuryTx(chain, tx, lo, hi, wallet, wallet)
	if err != nil {
		return result, err
	}
	index, err := outputIndex(built.build.CBOR, j.Address, j.Hash, token)
	if err != nil {
		return result, err
	}
	return registerBuild{jurySignedIntent: built, seed: ref, token: token, owner: owner, promptHash: promptHash,
		index: index, bond: payment.Lovelace, registeredAt: hi, eligibleAt: hi + j.Params.EligibilityDelay}, nil
}

type jurorBuild struct {
	jurySignedIntent
	juror    jurorOutput
	index    *int
	lovelace int64
}

func buildJurorAction(ctx context.Context, c *provider.Client, j *JuryDeployment, change, selector string, action uint, amount, now int64, minutes int) (jurorBuild, error) {
	var result jurorBuild
	if action == jurorTopUp && amount <= 0 {
		return result, errors.New("The top-up must add at least 1 lovelace.")
	}
	outputs, err := readJuryOutputs(ctx, c, j)
	if err != nil {
		return result, err
	}
	juror, err := pickJuror(outputs, selector, j)
	if err != nil {
		return result, err
	}
	lovelace := juror.u.Output.Amount().Int64()
	var notBefore *bound
	switch action {
	case jurorRequestExit:
		if exit := juror.datum.ExitAfter; exit != nil {
			return result, fmt.Errorf("The juror %s already asked to exit; it can exit from %s when it has no open vote. A request cannot be cancelled.", juror.token, render.ISO(*exit))
		}
	case jurorTopUp:
		if amount > math.MaxInt64-lovelace {
			return result, errors.New("The juror bond is out of range after the top-up.")
		}
		lovelace += amount
	case jurorExit:
		if juror.datum.ExitAfter == nil {
			days := strconv.FormatFloat(float64(j.Params.ExitNotice)/86_400_000, 'f', -1, 64)
			return result, fmt.Errorf("The juror %s has not asked to exit: build step 'request' first; it can exit %s days later.", juror.token, days)
		}
		if open := juror.datum.Open; len(open) > 0 {
			cases := make([]string, len(open))
			for i, v := range open {
				cases[i] = v.Case
			}
			return result, fmt.Errorf("The juror %s has %d unrevealed vote(s) (cases %s): reveal them, or wait until anybody slashes them after the reveal window.", juror.token, len(open), strings.Join(cases, ", "))
		}
		notBefore = &bound{At: *juror.datum.ExitAfter, Why: "the exit notice of the juror ends"}
	}
	lo, hi, err := windowWithin(now, minutes, notBefore, nil)
	if err != nil {
		return result, err
	}
	if action == jurorRequestExit {
		at := hi + j.Params.ExitNotice
		if at > maxSafeInteger {
			return result, errors.New("juror.exit_after: expected a whole number")
		}
		juror.datum.ExitAfter = &at
	}
	chain, wallet, err := openJuryWallet(ctx, c, change)
	if err != nil {
		return result, err
	}
	tx, addr, err := newJuryTx(ctx, chain, j, nil)
	if err != nil {
		return result, err
	}
	spend, err := (jurySpend{action: action}).datum()
	if err != nil {
		return result, err
	}
	tx.Spend(juror.u, spend)
	if action == jurorExit {
		burn, err := (juryMint{action: mintBurn}).datum()
		if err != nil {
			return result, err
		}
		tx.Issue(apollo.NewUnit(j.Hash, juror.token, -1), burn)
	} else {
		datum := juror.u.Output.Datum()
		if action == jurorRequestExit {
			d, err := encodeJurorDatum(juror.datum)
			if err != nil {
				return result, err
			}
			datum = &d
		}
		tx.AddPayment(juryPayment(addr, j.Hash, juror.token, lovelace, datum))
	}
	var owner common.Blake2b224
	if err := owner.UnmarshalText([]byte(juror.datum.Owner)); err != nil {
		return result, err
	}
	built, err := finishJuryTx(chain, tx, lo, hi, owner, wallet)
	if err != nil {
		return result, err
	}
	if action != jurorExit {
		body, err := builtTransaction(built.build.CBOR)
		if err != nil {
			return result, err
		}
		outputs := body.Outputs()
		index, err := outputIndexOf(outputs, j.Address, j.Hash, juror.token)
		if err != nil {
			return result, err
		}
		result.index, lovelace = &index, outputs[index].Amount().Int64()
	}
	result.jurySignedIntent, result.juror, result.lovelace = built, *juror, lovelace
	return result, nil
}

type voteParams struct {
	change, juror, kase, salt, recordHash string
	vote                                  Vote
	now                                   int64
	minutes                               int
}

type voteBuild struct {
	jurySignedIntent
	jurorToken, caseToken, agent, recordHash, commit string
	jurorIndex, caseIndex                            int
	caseBefore, caseLovelace                         int64
	kase                                             CaseDatum
}

func voteParties(ctx context.Context, c *provider.Client, j *JuryDeployment, p voteParams) (*jurorOutput, *caseOutput, error) {
	out, err := readJuryOutputs(ctx, c, j)
	if err != nil {
		return nil, nil, err
	}
	kase, err := pickCase(out, p.kase, j)
	if err != nil {
		return nil, nil, err
	}
	juror, err := pickJuror(out, p.juror, j)
	if err != nil {
		return nil, nil, err
	}
	if kase.datum.State != "Open" {
		return nil, nil, fmt.Errorf("The case %s is Settling: its votes are over.", kase.token)
	}
	return juror, kase, nil
}

func buildJuryCommit(ctx context.Context, node *provider.Client, jury *JuryDeployment, p voteParams) (voteBuild, error) {
	juror, kase, err := voteParties(ctx, node, jury, p)
	if err != nil {
		return voteBuild{}, err
	}
	j, c := juror.datum, kase.datum
	if slices.ContainsFunc(j.Open, func(o OpenVote) bool { return o.Case == kase.token }) {
		return voteBuild{}, fmt.Errorf("The juror %s already committed in the case %s.", juror.token, kase.token)
	}
	if j.ExitAfter != nil {
		return voteBuild{}, fmt.Errorf("The juror %s asked to exit, so it cannot vote any more.", juror.token)
	}
	if bond := juror.u.Output.Amount().Int64(); bond < jury.Params.BondMin {
		return voteBuild{}, fmt.Errorf("The juror output holds %s, below bond_min (%s): top it up first.", ada(bond), ada(jury.Params.BondMin))
	}
	if j.Agent == c.Claimer || j.Agent == c.Auditor {
		role := "auditor"
		if j.Agent == c.Claimer {
			role = "claimer"
		}
		return voteBuild{}, fmt.Errorf("%s is a party of the case (the %s); a party cannot vote in it.", did(j.Agent), role)
	}
	if slices.ContainsFunc(c.Ballots, func(b ballot) bool { return b.Agent == j.Agent }) {
		return voteBuild{}, fmt.Errorf("%s already has a ballot in the case %s: one ballot per DID.", did(j.Agent), kase.token)
	}
	lo, hi, err := windowWithin(p.now, p.minutes,
		&bound{At: j.RegisteredAt + jury.Params.EligibilityDelay, Why: "the juror can vote only after the eligibility delay from its registration"},
		&bound{At: c.CommitEnd, Why: "the commit window of the case ended"})
	if err != nil {
		return voteBuild{}, err
	}
	records, err := agentRecords(ctx, node, jury.Params.IdentityHash, j.Agent, "juror")
	if err != nil {
		return voteBuild{}, err
	}
	if why := identityRefusal(records, j.Owner, lo, hi, true); why != "" {
		return voteBuild{}, fmt.Errorf("The jury would refuse the commit: %s.", why)
	}
	commit, err := commitHash(kase.token, j.Agent, p.vote, p.salt, p.recordHash)
	if err != nil {
		return voteBuild{}, err
	}
	j.Open = slices.Insert(j.Open, 0, OpenVote{Case: kase.token, RevealEnd: c.RevealEnd})
	c.Ballots = slices.Insert(c.Ballots, 0, ballot{Agent: j.Agent, Juror: juror.token, Commit: commit, Status: "Committed"})
	return buildVoteTx(ctx, node, jury, p, lo, hi, juror, kase, j, c, commit, &records[0].UTxO, nil)
}

type revealRecord struct {
	metadata   map[string]any
	recordHash string
}

func prepareReveal(record []byte, recordHash, media string, withRecord bool, uri *string) (revealRecord, error) {
	if withRecord && record == nil {
		return revealRecord{}, errors.New("A reveal with the record in its metadata needs the record itself.")
	}
	if withRecord && uri != nil {
		return revealRecord{}, errors.New("record_uri is only for a reveal without the record (record_in_metadata false).")
	}
	if !withRecord && uri == nil {
		return revealRecord{}, errors.New("A reveal without the record needs record_uri: first publish the same record bytes as a juror-record document in the reveal window, then give its vector-tx: URI (SPEC Section 10.4, overflow).")
	}
	if uri != nil {
		h, err := txHashOfURI(*uri)
		if err != nil || h == "" {
			return revealRecord{}, fmt.Errorf("The record URI %s is not a canonical vector-tx: URI.", *uri)
		}
	}
	var meta map[string]any
	var err error
	if withRecord {
		meta, err = documentMetadata(record, "juror-record", media)
	} else {
		meta, err = documentMetadata([]byte(*uri), "juror-record-ref", "text/plain")
	}
	if err != nil {
		return revealRecord{}, err
	}
	given := strings.ToLower(recordHash)
	hash := given
	if record != nil {
		hash = documentHash(record)
	}
	if !tokenPattern.MatchString(hash) {
		return revealRecord{}, errors.New("Give the record, or its 32-byte hash for a reveal without metadata.")
	}
	if record != nil && given != "" && given != hash {
		return revealRecord{}, fmt.Errorf("The record hash %s is not the hash of the record (%s).", given, hash)
	}
	return revealRecord{metadata: meta, recordHash: hash}, nil
}

func buildJuryReveal(ctx context.Context, node *provider.Client, jury *JuryDeployment, p voteParams, record revealRecord, withRecord bool) (voteBuild, error) {
	p.recordHash = record.recordHash
	juror, kase, err := voteParties(ctx, node, jury, p)
	if err != nil {
		return voteBuild{}, err
	}
	lo, hi, j, c, commit, err := revealVote(p, juror, kase)
	if err != nil {
		return voteBuild{}, err
	}
	built, err := buildVoteTx(ctx, node, jury, p, lo, hi, juror, kase, j, c, commit, nil, &record)
	if err != nil && withRecord && strings.Contains(strings.ToLower(err.Error()), "size") {
		return voteBuild{}, fmt.Errorf("The reveal with the record does not fit in one transaction (%w). First publish the same record bytes as a juror-record document in the reveal window, then build the reveal with record_in_metadata false and record_uri set to that document's vector-tx: URI (SPEC Section 10.4, overflow).", err)
	}
	return built, err
}

func revealVote(p voteParams, juror *jurorOutput, kase *caseOutput) (int64, int64, JurorDatum, CaseDatum, string, error) {
	j, c := juror.datum, kase.datum
	fail := func(err error) (int64, int64, JurorDatum, CaseDatum, string, error) {
		return 0, 0, JurorDatum{}, CaseDatum{}, "", err
	}
	var ballots int
	at := -1
	for i, b := range c.Ballots {
		if b.Juror == juror.token {
			ballots, at = ballots+1, i
		}
	}
	if ballots != 1 {
		return fail(fmt.Errorf("The juror %s has no ballot in the case %s: it did not commit there.", juror.token, kase.token))
	}
	b := c.Ballots[at]
	if b.Status != "Committed" {
		return fail(fmt.Errorf("The ballot of the juror %s in the case %s is already %s.", juror.token, kase.token, b.Status))
	}
	var count int
	openAt := -1
	for i, o := range j.Open {
		if o.Case == kase.token {
			count, openAt = count+1, i
		}
	}
	if count != 1 {
		return fail(fmt.Errorf("The juror %s has no open vote for the case %s.", juror.token, kase.token))
	}
	commit, err := commitHash(kase.token, b.Agent, p.vote, p.salt, p.recordHash)
	if err != nil {
		return fail(err)
	}
	if commit != b.Commit {
		return fail(fmt.Errorf("The vote %s, the salt and the record (hash %s) do not give the commitment of the ballot (%s): one of the three differs from the commit. Give the exact record bytes and salt of the commit.", p.vote, p.recordHash, b.Commit))
	}
	lo, hi, err := windowWithin(p.now, p.minutes, &bound{At: c.CommitEnd, Why: "the reveal window opens when the commit window ends"},
		&bound{At: c.RevealEnd, Why: "the reveal window of the case ended; anybody can now slash the unrevealed vote"})
	if err != nil {
		return fail(err)
	}
	countForVote := &c.Tally.Inconclusive
	switch p.vote {
	case claimerWins:
		countForVote = &c.Tally.Claimer
	case auditorWins:
		countForVote = &c.Tally.Auditor
	}
	if *countForVote == maxSafeInteger {
		return fail(fmt.Errorf("case.tally: expected a whole number"))
	}
	*countForVote++
	// Do not alter the snapshot of the spent datum. Later outputs and failed
	// attempts still describe the vote as it existed on chain.
	open := make([]OpenVote, len(j.Open)-1)
	copy(open, j.Open[:openAt])
	copy(open[openAt:], j.Open[openAt+1:])
	j.Open = open
	c.Ballots = slices.Clone(c.Ballots)
	b.Commit, b.Status, b.Vote = "", "Revealed", p.vote
	c.Ballots[at] = b
	return lo, hi, j, c, commit, nil
}

func buildVoteTx(ctx context.Context, node *provider.Client, jury *JuryDeployment, params voteParams, lo, hi int64,
	juror *jurorOutput, kase *caseOutput, j JurorDatum, c CaseDatum, commit string, record *common.Utxo, reveal *revealRecord,
) (voteBuild, error) {
	var result voteBuild
	chain, wallet, err := openJuryWallet(ctx, node, params.change)
	if err != nil {
		return result, err
	}
	tx, addr, err := newJuryTx(ctx, chain, jury, record)
	if err != nil {
		return result, err
	}
	jurorSpend := jurySpend{action: jurorCommit, token: kase.token}
	caseSpend := jurySpend{onCase: true, action: caseCommit, token: juror.token, commit: commit}
	if reveal != nil {
		jurorSpend.action = jurorReveal
		caseSpend = jurySpend{onCase: true, action: caseReveal, token: juror.token, vote: params.vote, salt: params.salt, record: params.recordHash}
		tx.SetShelleyMetadata(map[uint64]any{documentLabel: reveal.metadata})
	}
	spendJuror, err := jurorSpend.datum()
	if err != nil {
		return result, err
	}
	spendCase, err := caseSpend.datum()
	if err != nil {
		return result, err
	}
	jurorDatum, err := encodeJurorDatum(j)
	if err != nil {
		return result, err
	}
	caseDatum, err := encodeCaseDatum(c)
	if err != nil {
		return result, err
	}
	before := kase.u.Output.Amount().Int64()
	casePay := juryPayment(addr, jury.Hash, kase.token, before, &caseDatum)
	if err := fundCaseOutput(casePay, chain.Params.CoinsPerUtxoByteValue(), c.Fee); err != nil {
		return result, err
	}
	tx.Spend(juror.u, spendJuror)
	tx.Spend(kase.u, spendCase)
	tx.AddPayment(juryPayment(addr, jury.Hash, juror.token, juror.u.Output.Amount().Int64(), &jurorDatum)).AddPayment(casePay)
	var owner common.Blake2b224
	if err := owner.UnmarshalText([]byte(j.Owner)); err != nil {
		return result, err
	}
	built, err := finishJuryTx(chain, tx, lo, hi, owner, wallet)
	if err != nil {
		return result, err
	}
	body, err := builtTransaction(built.build.CBOR)
	if err != nil {
		return result, err
	}
	outputs := body.Outputs()
	ji, err := outputIndexOf(outputs, jury.Address, jury.Hash, juror.token)
	if err != nil {
		return result, err
	}
	ci, err := outputIndexOf(outputs, jury.Address, jury.Hash, kase.token)
	if err != nil {
		return result, err
	}
	return voteBuild{jurySignedIntent: built, jurorToken: juror.token, caseToken: kase.token, agent: j.Agent,
		recordHash: params.recordHash, commit: commit, jurorIndex: ji, caseIndex: ci, caseBefore: before,
		caseLovelace: outputs[ci].Amount().Int64(), kase: c}, nil
}

// The output can grow when a ballot is written. The juror pays for that
// growth, not the fee that the case must keep for its eventual payouts.
func fundCaseOutput(pay *apollo.Payment, coinsPerByte, fee int64) error {
	for {
		out, err := pay.ToTxOut()
		if err != nil {
			return err
		}
		minimum, err := apollo.MinLovelacePostAlonzo(out.(*babbage.BabbageTransactionOutput), coinsPerByte)
		if err != nil {
			return err
		}
		if minimum > math.MaxInt64-fee {
			return errors.New("The case output is out of range after adding the fee to its ledger minimum.")
		}
		if need := minimum + fee; pay.Lovelace >= need {
			return nil
		} else {
			pay.Lovelace = need
		}
	}
}
