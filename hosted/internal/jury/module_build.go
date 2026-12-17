package jury

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const (
	moduleFeeBuffer   = 3_000_000
	moduleURIBytes    = 64
	moduleJuryTime    = 6*3_600_000 + 10*60_000
	moduleClaimerRole = "claimer (the claimer credential of the claim)"
	moduleAuditorRole = "auditor (the auditor credential of the challenge)"
)

func defaultChallengeWindow(m Module1Deployment) int64 {
	return min(m.Protocol.MaxChallengeWindow, max(m.Protocol.MinChallengeWindow, m.Protocol.MaxChallengeWindow*8/10))
}

func moduleClaimWindow(m Module1Deployment, minutes *float64) (int64, error) {
	if minutes == nil {
		return defaultChallengeWindow(m), nil
	}
	minMS, maxMS := m.Protocol.MinChallengeWindow, m.Protocol.MaxChallengeWindow
	if *minutes <= 0 || *minutes > float64(maxMS/60_000) || *minutes != math.Trunc(*minutes) || int64(*minutes)*60_000 < minMS {
		return 0, fmt.Errorf("The challenge window must be from %v min to %v min.", float64(minMS)/60_000, float64(maxMS)/60_000)
	}
	return int64(*minutes) * 60_000, nil
}

type moduleBuild struct {
	ledger.Build
	lo, hi int64
	key    string
}

func (b moduleBuild) text(title, role string, facts [][2]string, extra map[string]any, note string) (string, error) {
	var signers ledger.Signers
	signers.Add(b.key, role)
	signers.Add(b.key, ledger.WalletRole)
	return render.BuildText(title, facts, b.Build, b.lo, b.hi, signers, extra, note)
}

type moduleWallet struct {
	*ledger.Chain
	key        common.Blake2b224
	collateral common.Utxo
}

func openModuleWallet(ctx context.Context, c *provider.Client, address string) (moduleWallet, error) {
	chain, err := ledger.Open(ctx, c, address)
	if err != nil {
		return moduleWallet{}, err
	}
	key, err := chain.WalletKey()
	if err != nil {
		return moduleWallet{}, err
	}
	collateral := module1Collateral(chain.Wallet)
	if collateral == nil {
		return moduleWallet{}, errors.New("Collateral required: the wallet must hold one pure AP3X output of at least 5 AP3X. The builder refuses to build without it: the ledger needs collateral for a transaction that runs a script.")
	}
	return moduleWallet{chain, key, *collateral}, nil
}

func (w moduleWallet) newTx(refs []common.Utxo, lo, hi int64) (*ledger.Tx, error) {
	w.Refs = ledger.Dedup(refs)
	tx, err := w.NewTx()
	if err != nil {
		return nil, err
	}
	// Pin the collateral before adding inputs. The Module-1 wallet selection
	// may spend this same output on the successful path.
	tx.AddCollateral(w.collateral).AddRequiredSigner(w.key)
	const collateralTarget = 5_000_000
	amount := w.collateral.Output.Amount().Int64()
	if remainder := amount - collateralTarget; remainder > 0 {
		output := apollo.NewBabbageOutput(w.Address, apollo.NewSimpleValue(uint64(remainder)), nil, nil)
		minimum, err := apollo.MinLovelacePostAlonzo(&output, w.Params.CoinsPerUtxoByteValue())
		if err != nil {
			return nil, err
		}
		if remainder < minimum {
			tx.SetCollateralAmount(amount)
		}
	}
	if err := w.Window(tx, lo, hi); err != nil {
		return nil, err
	}
	return tx, nil
}

func (w moduleWallet) finish(tx *ledger.Tx, lo, hi int64) (moduleBuild, error) {
	b, err := ledger.Finish(tx, 0)
	return moduleBuild{b, lo, hi, w.key.String()}, err
}

func moduleRecordUTxOs(ctx context.Context, c *provider.Client, m Module1Deployment) ([]common.Utxo, error) {
	refs, err := c.ByRef(ctx, []string{m.CrossRefs, m.Params})
	if err != nil {
		return nil, err
	}
	var cross, params *common.Utxo
	for i, u := range refs {
		switch ledger.Ref(u) {
		case m.CrossRefs:
			cross = &refs[i]
		case m.Params:
			params = &refs[i]
		}
	}
	if cross == nil {
		return nil, fmt.Errorf("The Module-1 cross_refs output %s of the manifest is not an unspent output on the node.", m.CrossRefs)
	}
	if params == nil {
		return nil, fmt.Errorf("The Module-1 params output %s of the manifest is not an unspent output on the node.", m.Params)
	}
	var policy common.Blake2b224
	if err := policy.UnmarshalText([]byte(m.RefsTokenPolicy)); err != nil {
		return nil, err
	}
	assets := cross.Output.Assets()
	if assets == nil || len(assets.Assets(policy)) == 0 {
		return nil, fmt.Errorf("The Module-1 cross_refs output %s holds no token of the refs policy %s, so the Module-1 scripts would not find it.", m.CrossRefs, m.RefsTokenPolicy)
	}
	return []common.Utxo{*cross, *params}, nil
}

func moduleReferences(ctx context.Context, c *provider.Client, m Module1Deployment, challenge bool) ([]common.Utxo, error) {
	claimRef, err := readScriptRef(ctx, c, m.Claim, "Module-1 claim")
	if err != nil {
		return nil, err
	}
	refs := []common.Utxo{claimRef}
	if challenge {
		ref, err := readScriptRef(ctx, c, m.Challenge, "Module-1 challenge")
		if err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	data, err := moduleRecordUTxOs(ctx, c, m)
	if err != nil {
		return nil, err
	}
	return append(refs, data...), nil
}

func checkedModuleOutputs(b moduleBuild, seed, what string) ([]common.TransactionOutput, error) {
	tx, err := builtTransaction(b.CBOR)
	if err != nil {
		return nil, err
	}
	inputs := tx.Inputs()
	if len(inputs) == 0 {
		return nil, errors.New("The built transaction has no input.")
	}
	first := slices.MinFunc(inputs, ledgerOrder)
	if ref := fmt.Sprintf("%s#%d", first.Id(), first.Index()); ref != seed {
		return nil, fmt.Errorf("The built transaction spends %s before the seed %s, so the %s token would have another name; nothing is returned.", ref, seed, what)
	}
	return tx.Outputs(), nil
}

func checkModuleDocument(hash, uri, what string) error {
	if !documentLowerHash.MatchString(hash) {
		return fmt.Errorf("The %s hash must be 32 bytes (64 hex characters): blake2b-256 of the %s document.", what, what)
	}
	if len(uri) < 1 || len(uri) > moduleURIBytes {
		return fmt.Errorf("The %s URI must be 1 to %d bytes.", what, moduleURIBytes)
	}
	return nil
}

type moduleClaimBuild struct {
	moduleBuild
	datum       ClaimDatum
	token, seed string
	output      int
}

func buildModuleClaim(ctx context.Context, c *provider.Client, m Module1Deployment, wallet moduleWalletInput, agent, hash, uri, typ string, stake, now int64, minutes *float64) (moduleClaimBuild, error) {
	var b moduleClaimBuild
	if stake < m.Protocol.MinClaimStake {
		return b, fmt.Errorf("The claim stake must be at least %s (min_claim_stake of the deployment).", ada(m.Protocol.MinClaimStake))
	}
	if stake > math.MaxInt64-moduleFeeBuffer {
		return b, errors.New("The claim stake is out of range.")
	}
	window, err := moduleClaimWindow(m, minutes)
	if err != nil {
		return b, err
	}
	if len(typ) < 1 || len(typ) > 64 {
		return b, errors.New("The claim type must be 1 to 64 bytes of text.")
	}
	if err := checkModuleDocument(hash, uri, "claim"); err != nil {
		return b, err
	}
	lo, hi, err := ledger.WindowAt(now, int(wallet.Minutes))
	if err != nil {
		return b, err
	}
	w, err := openModuleWallet(ctx, c, wallet.Address)
	if err != nil {
		return b, err
	}
	records, err := agentRecords(ctx, c, m.IdentityHash, agent, "claimer")
	if err != nil {
		return b, err
	}
	if reason := identityRefusal(records, w.key.String(), lo, hi, false); reason != "" {
		return b, fmt.Errorf("Module-1 would refuse the claim: %s.", reason)
	}
	refs, err := moduleReferences(ctx, c, m, false)
	if err != nil {
		return b, err
	}
	for _, entry := range records {
		refs = append(refs, entry.UTxO)
	}
	inputs := module1Inputs(w.Wallet, stake+moduleFeeBuffer)
	b.seed = ledger.Ref(inputs[0])
	b.token, err = seedTokenName(claimPrefix, b.seed)
	if err != nil {
		return b, err
	}
	b.datum = ClaimDatum{
		ClaimerDID: agent, ClaimerCredential: Credential{Type: "VerificationKey", Hash: w.key.String()}, ClaimHash: hash,
		ClaimType: hex.EncodeToString([]byte(typ)), StorageURI: hex.EncodeToString([]byte(uri)), StakeAmount: stake,
		SubmittedAt: lo + 30_000, ChallengeWindow: window, State: "Open",
	}
	encoded, err := encodeClaimDatum(b.datum)
	if err != nil {
		return b, err
	}
	datum, err := ledger.Datum(encoded)
	if err != nil {
		return b, err
	}
	redeemer, err := voidRedeemer(0)
	if err != nil {
		return b, err
	}
	address, err := common.NewAddress(m.Claim.Address)
	if err != nil {
		return b, err
	}
	tx, err := w.newTx(refs, lo, hi)
	if err != nil {
		return b, err
	}
	for _, u := range inputs {
		tx.AddInput(u)
	}
	unit := apollo.NewUnit(m.Claim.Hash, b.token, 1)
	tx.Issue(unit, redeemer)
	tx.PayToContract(address, &datum, stake, unit)
	b.moduleBuild, err = w.finish(tx, lo, hi)
	if err != nil {
		return b, err
	}
	outputs, err := checkedModuleOutputs(b.moduleBuild, b.seed, "claim")
	if err != nil {
		return b, err
	}
	b.output, err = outputIndexOf(outputs, m.Claim.Address, m.Claim.Hash, b.token)
	return b, err
}

type moduleClaimName struct{ token, ref string }

func namedModuleClaim(name string) (moduleClaimName, error) {
	if ref := canonicalRef(name); ref != "" {
		return moduleClaimName{ref: ref}, nil
	}
	name = strings.ToLower(strings.TrimSpace(name))
	if documentLowerHash.MatchString(name) {
		return moduleClaimName{token: name}, nil
	}
	return moduleClaimName{}, errors.New("Name the claim by its claim token name (64 hex) or by its claim output reference (<txid>#<index>).")
}

type moduleClaimUTxO struct {
	utxo  common.Utxo
	token string
	datum ClaimDatum
}

func findModuleClaim(ctx context.Context, c *provider.Client, m Module1Deployment, name moduleClaimName) (moduleClaimUTxO, error) {
	var claim moduleClaimUTxO
	if name.token != "" {
		u, err := findTokenOutputAtScript(ctx, c, m.Claim.Hash, name.token)
		if err != nil {
			return claim, err
		}
		if u == nil {
			return claim, fmt.Errorf("No live claim holds the claim token %s: the claim was withdrawn or resolved, or the name is wrong. A claim at an address with a stake part is found through Koios, which can lag the node: name it by its output reference then.", name.token)
		}
		claim.utxo = *u
	} else {
		refs, err := c.ByRef(ctx, []string{name.ref})
		if err != nil {
			return claim, err
		}
		if len(refs) != 1 || ledger.Ref(refs[0]) != name.ref {
			return claim, fmt.Errorf("The claim output %s is not an unspent output: the claim moved (it was challenged) or ended.", name.ref)
		}
		claim.utxo = refs[0]
	}
	claim.token = tokenAtScript(claim.utxo, m.Claim.Hash)
	if claim.token == "" {
		return claim, fmt.Errorf("%s is not a Module-1 claim output: it is not at an address with the claim script %s as its payment credential, or it does not hold exactly one claim token.", ledger.Ref(claim.utxo), m.Claim.Hash)
	}
	datum := claim.utxo.Output.Datum()
	if datum == nil {
		return claim, fmt.Errorf("The claim %s has no inline datum.", ledger.Ref(claim.utxo))
	}
	var err error
	claim.datum, err = decodeClaimDatum(datum.Cbor())
	return claim, err
}

type moduleChallengeBuild struct {
	moduleBuild
	claim               moduleClaimUTxO
	datum               ChallengeDatum
	token, seed         string
	output, claimOutput int
}

func buildModuleChallenge(ctx context.Context, c *provider.Client, m Module1Deployment, wallet moduleWalletInput, agent string, name moduleClaimName, hash, uri string, stake, deadline, now int64) (moduleChallengeBuild, error) {
	var b moduleChallengeBuild
	if deadline <= 0 {
		return b, errors.New("The resolution deadline must be a positive number of milliseconds.")
	}
	if err := checkModuleDocument(hash, uri, "evidence"); err != nil {
		return b, err
	}
	claim, err := findModuleClaim(ctx, c, m, name)
	if err != nil {
		return b, err
	}
	if claim.datum.State != "Open" {
		return b, fmt.Errorf("The claim %s is %s; only an Open claim can be challenged.", claim.token, claim.datum.State)
	}
	if claim.datum.ClaimerDID == agent {
		return b, fmt.Errorf("The auditor did:vector:%s is the claimer of this claim; an agent cannot audit its own claim.", agent)
	}
	if stake < claim.datum.StakeAmount {
		return b, fmt.Errorf("The challenge stake must be at least the claim stake, %s.", ada(claim.datum.StakeAmount))
	}
	if stake > math.MaxInt64-moduleFeeBuffer {
		return b, errors.New("The challenge stake is out of range.")
	}
	claimDeadline := claim.datum.SubmittedAt + claim.datum.ChallengeWindow
	lo, hi, err := windowWithin(now, int(wallet.Minutes), nil, &bound{At: claimDeadline - 1000, Why: "the challenge window of the claim ends at " + render.ISO(claimDeadline)})
	if err != nil {
		return b, err
	}
	w, err := openModuleWallet(ctx, c, wallet.Address)
	if err != nil {
		return b, err
	}
	records, err := agentRecords(ctx, c, m.IdentityHash, agent, "auditor")
	if err != nil {
		return b, err
	}
	if reason := identityRefusal(records, w.key.String(), lo, hi, false); reason != "" {
		return b, fmt.Errorf("Module-1 would refuse the challenge: %s.", reason)
	}
	refs, err := moduleReferences(ctx, c, m, true)
	if err != nil {
		return b, err
	}
	for _, entry := range records {
		refs = append(refs, entry.UTxO)
	}
	inputs := module1Inputs(w.Wallet, stake+moduleFeeBuffer)
	seed := inputs[0]
	if ledgerOrder(claim.utxo.Id, seed.Id) < 0 {
		seed = claim.utxo
	}
	b.seed = ledger.Ref(seed)
	b.token, err = seedTokenName(challengePrefix, b.seed)
	if err != nil {
		return b, err
	}
	b.datum = ChallengeDatum{
		ClaimRef: ledger.Ref(claim.utxo), AuditorDID: agent, AuditorCredential: Credential{Type: "VerificationKey", Hash: w.key.String()},
		StakeAmount: stake, EvidenceHash: hash, EvidenceURI: hex.EncodeToString([]byte(uri)), ChallengedAt: now - now%1000,
		ResolutionDeadline: deadline, State: ChallengeState{Type: "PendingOracle"}, ClaimToken: claim.token,
	}
	encoded, err := encodeChallengeDatum(b.datum)
	if err != nil {
		return b, err
	}
	datum, err := ledger.Datum(encoded)
	if err != nil {
		return b, err
	}
	claim.datum.State = "Challenged"
	continuing, err := encodeClaimDatum(claim.datum)
	if err != nil {
		return b, err
	}
	claimDatum, err := ledger.Datum(continuing)
	if err != nil {
		return b, err
	}
	mint, err := voidRedeemer(0)
	if err != nil {
		return b, err
	}
	mark, err := voidRedeemer(2)
	if err != nil {
		return b, err
	}
	address, err := common.NewAddress(m.Challenge.Address)
	if err != nil {
		return b, err
	}
	out := claim.utxo.Output
	payment, err := apollo.NewPaymentFromValue(out.Address(), apollo.NewValue(out.Amount().Uint64(), out.Assets()))
	if err != nil {
		return b, err
	}
	payment.Datum, payment.IsInline = &claimDatum, true
	tx, err := w.newTx(refs, lo, hi)
	if err != nil {
		return b, err
	}
	tx.Spend(claim.utxo, mark)
	for _, u := range inputs {
		tx.AddInput(u)
	}
	unit := apollo.NewUnit(m.Challenge.Hash, b.token, 1)
	tx.Issue(unit, mint)
	tx.PayToContract(address, &datum, stake, unit).AddPayment(payment)
	b.moduleBuild, err = w.finish(tx, lo, hi)
	if err != nil {
		return b, err
	}
	outputs, err := checkedModuleOutputs(b.moduleBuild, b.seed, "challenge")
	if err != nil {
		return b, err
	}
	b.output, err = outputIndexOf(outputs, m.Challenge.Address, m.Challenge.Hash, b.token)
	if err != nil {
		return b, err
	}
	b.claim = claim
	b.claimOutput, err = outputIndexOf(outputs, out.Address().String(), m.Claim.Hash, claim.token)
	return b, err
}

type moduleWithdrawal struct {
	moduleBuild
	claim moduleClaimUTxO
}

func buildModuleWithdrawal(ctx context.Context, c *provider.Client, m Module1Deployment, wallet moduleWalletInput, name moduleClaimName, now int64) (moduleWithdrawal, error) {
	var b moduleWithdrawal
	claim, err := findModuleClaim(ctx, c, m, name)
	if err != nil {
		return b, err
	}
	if claim.datum.State != "Open" {
		return b, fmt.Errorf("The claim %s is %s; only an Open claim can be withdrawn (claim.ak validate_withdraw_claim). A claim that was challenged ends through its dispute: the stake follows the verdict.", claim.token, claim.datum.State)
	}
	w, err := openModuleWallet(ctx, c, wallet.Address)
	if err != nil {
		return b, err
	}
	credential := claim.datum.ClaimerCredential
	if key := w.key.String(); credential.Type != "VerificationKey" || credential.Hash != key {
		description := credential.Hash
		if credential.Type != "VerificationKey" {
			description = "a script, " + description
		}
		return b, fmt.Errorf("The wallet key %s is not the claimer credential of the claim %s (%s): only the claimer credential can withdraw it (claim.ak validate_withdraw_claim).", key, claim.token, description)
	}
	deadline := claim.datum.SubmittedAt + claim.datum.ChallengeWindow
	lo, hi, err := windowWithin(now, int(wallet.Minutes), &bound{At: deadline + 1, Why: "the challenge window of the claim ends at " + render.ISO(deadline) + ", and a withdrawal must start after it"}, nil)
	if err != nil {
		return b, err
	}
	refs, err := moduleReferences(ctx, c, m, false)
	if err != nil {
		return b, err
	}
	redeemer, err := voidRedeemer(1)
	if err != nil {
		return b, err
	}
	tx, err := w.newTx(refs, lo, hi)
	if err != nil {
		return b, err
	}
	tx.Spend(claim.utxo, redeemer)
	tx.Issue(apollo.NewUnit(m.Claim.Hash, claim.token, -1), redeemer)
	tx.PayToAddress(w.Address, claim.datum.StakeAmount)
	b.moduleBuild, err = w.finish(tx, lo, hi)
	if err != nil {
		return b, err
	}
	built, err := builtTransaction(b.CBOR)
	if err != nil {
		return b, err
	}
	out := built.Outputs()
	if len(out) == 0 || out[0].Address().String() != wallet.Address || !out[0].Amount().IsInt64() || out[0].Amount().Int64() != claim.datum.StakeAmount {
		return b, errors.New("The built transaction does not have the payout of the stake as output 0 (the address of the wallet and exactly the stake), so the payout reference would point at the wrong output; nothing is returned.")
	}
	b.claim = claim
	return b, nil
}
