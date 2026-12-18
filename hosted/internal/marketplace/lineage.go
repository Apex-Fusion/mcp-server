package marketplace

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/plutigo/data"
)

// Vector mainnet's original marketplace deployment remains usable for spends.
const (
	legacyEscrowHash      = "810ee059cd7819ce8f995ae438bbb06fef10017b4a17929cf971a912"
	legacyEscrowReference = "c8d84c6d67ec67a1efe5e9c6c06d53020e05d1bb96d1c55ecb1eb7d5010c4d54#0"
	identityEscrowRefEnv  = "VECTOR_IDENTITY_ESCROW_REF_UTXO"
	escrowNotConfigured   = "The identity registry is not configured on this server: set VECTOR_IDENTITY_LEGACY_ROOT and VECTOR_IDENTITY_CONFIG_SEED to the values published with the identity registry deployment (did:vector method specification, Section 4)."
)

// Escrow is the live node output and the terms confirmed against Koios history.
// Ref identifies the output the caller named, which can already be spent.
type Escrow struct {
	Ref                            string
	Live                           common.Utxo
	Identity                       bool
	Buyer, Supplier, AgentID       string
	State                          string
	DeliverBy                      int64
	SubmittedAt                    int64
	HasSubmittedAt                 bool
	Price, BuyerBond, SupplierBond int64
	RefundAddress                  string
	RefundDatum                    []byte
	refundPointer                  bool
}

type escrowOutputRef struct {
	hash  string
	index uint32
}

func (r escrowOutputRef) String() string {
	return r.hash + "#" + strconv.FormatUint(uint64(r.index), 10)
}

func newEscrowOutputRef(hash string, index uint32) (escrowOutputRef, bool) {
	var decoded [32]byte
	if len(hash) != hex.EncodedLen(len(decoded)) {
		return escrowOutputRef{}, false
	}
	if _, err := hex.Decode(decoded[:], []byte(hash)); err != nil {
		return escrowOutputRef{}, false
	}
	return escrowOutputRef{hash: strings.ToLower(hash), index: index}, true
}

func parseEscrowRef(ref string) (escrowOutputRef, bool) {
	hash, index, ok := strings.Cut(ledger.Trim(ref), "#")
	if !ok {
		return escrowOutputRef{}, false
	}
	i, err := strconv.ParseUint(index, 10, 32)
	if err != nil {
		return escrowOutputRef{}, false
	}
	return newEscrowOutputRef(hash, uint32(i))
}

func escrowScriptCredential(a common.Address) string {
	switch a.Type() {
	case common.AddressTypeScriptKey, common.AddressTypeScriptScript, common.AddressTypeScriptPointer, common.AddressTypeScriptNone:
		return a.PaymentKeyHash().String()
	default:
		return ""
	}
}

func escrowAddressCredential(address string) string {
	a, err := common.NewAddress(address)
	if err != nil {
		return ""
	}
	return escrowScriptCredential(a)
}

type escrowCandidate struct {
	ref   escrowOutputRef
	datum escrowDatum
}

type escrowOutput struct {
	ref                 escrowOutputRef
	datum               escrowDatum
	address, credential string
	identity, spent     bool
	lovelace            int64
}

type escrowLive struct {
	utxo  common.Utxo
	datum escrowDatum
}

var safeEscrowNodeFailure = regexp.MustCompile(`^Ogmios request failed \([\w/]+\): (?:network error|invalid response|the node gave no list|-?\d+|error)`)

// A node error may include a status description or echo request data.
func escrowNodeFailure(err error) string {
	for ; err != nil; err = errors.Unwrap(err) {
		if reason := safeEscrowNodeFailure.FindString(err.Error()); reason != "" {
			return reason
		}
	}
	return "node request failed (network error or timeout)"
}

// Resolve follows the spends of ref when it is no longer live. Datum matches
// only select candidates. Each candidate must be linked by spends before a
// node output can be used to build a transaction.
func Resolve(ctx context.Context, c *provider.Client, d *deployment.Deployment, ref string) (Escrow, error) {
	at, ok := parseEscrowRef(ref)
	if !ok {
		return Escrow{}, fmt.Errorf("Invalid out ref %q: expected <64-hex txid>#<index>", ref)
	}
	root, err := readEscrowOutput(ctx, c, d, at)
	if err != nil {
		return Escrow{}, err
	}
	live, err := resolveEscrowOutput(ctx, c, d, root)
	if err != nil {
		return Escrow{}, err
	}
	if live == nil {
		return Escrow{}, fmt.Errorf("No live continuation of escrow %s found (spent, or not yet indexed); retry or check the explorer.", at)
	}
	return resolvedEscrow(at.String(), live.utxo, live.datum, root.identity)
}

// readEscrowOutput checks the terms of a Koios output, even if it is spent.
func readEscrowOutput(ctx context.Context, c *provider.Client, d *deployment.Deployment, root escrowOutputRef) (escrowOutput, error) {
	canonical := root.String()
	row, err := readEscrowKoiosRoot(ctx, c, root)
	if err != nil {
		return escrowOutput{}, err
	}
	credential := escrowAddressCredential(row.Address)
	identity := credential != "" && credential != legacyEscrowHash && d != nil && credential == d.EscrowHash
	if credential != legacyEscrowHash && !identity {
		if d == nil {
			if _, err := row.escrowDatum(true); err == nil {
				return escrowOutput{}, fmt.Errorf("Escrow %s is an identity-marketplace escrow. %s", canonical, escrowNotConfigured)
			}
		}
		return escrowOutput{}, fmt.Errorf("UTxO %s is not an escrow output: its payment credential is not the escrow script's.", canonical)
	}
	posted, err := row.escrowDatum(identity)
	if err != nil {
		return escrowOutput{}, fmt.Errorf("UTxO %s does not hold an escrow datum.", canonical)
	}
	if row.Spent == nil {
		observe.Fail(ctx)
		return escrowOutput{}, fmt.Errorf("Koios did not report whether escrow %s is spent; refusing to guess where it is.", canonical)
	}
	lovelace, valid := row.lovelace()
	if !valid {
		observe.Fail(ctx)
		return escrowOutput{}, fmt.Errorf("Koios did not report the value of escrow %s; refusing to guess whether it is funded.", canonical)
	}
	if remainder := lovelace - posted.price; remainder < posted.buyerBond || remainder-posted.buyerBond < posted.supplierBond {
		owed := big.NewInt(posted.price)
		owed.Add(owed, big.NewInt(posted.buyerBond))
		owed.Add(owed, big.NewInt(posted.supplierBond))
		return escrowOutput{}, fmt.Errorf("Escrow %s is not funded: its datum owes %s lovelace but the output holds %d; refusing to treat it as an escrow.", canonical, owed, lovelace)
	}
	return escrowOutput{ref: root, datum: posted, address: row.Address, credential: credential,
		identity: identity, spent: *row.Spent, lovelace: lovelace}, nil
}

// resolveEscrowOutput confirms the live output on the node. No continuation
// is distinct from incomplete or conflicting chain data.
func resolveEscrowOutput(ctx context.Context, c *provider.Client, d *deployment.Deployment, root escrowOutput) (*escrowLive, error) {
	canonical := root.ref.String()
	live, err := readEscrowNodeRef(ctx, c, root.ref)
	if err != nil {
		return nil, fmt.Errorf("Could not read escrow %s from the node: %s", canonical, escrowNodeFailure(err))
	}
	disagree := func(detail string) error {
		return fmt.Errorf("Koios and the node disagree about escrow %s: %s; retry in a minute.", canonical, detail)
	}
	chosen := escrowCandidate{ref: root.ref, datum: root.datum}
	exactAddress := ""
	if root.spent {
		if live != nil {
			return nil, disagree("Koios says it is spent, the node still lists it as unspent (one of them is behind)")
		}
		if root.identity {
			exactAddress = d.EscrowAddress
		}
		chosen, err = followEscrow(ctx, c, chosen, root.lovelace, root.credential, exactAddress, root.identity)
		if err != nil || chosen.ref.hash == "" {
			return nil, err
		}
		live, err = readEscrowNodeRef(ctx, c, chosen.ref)
		if err != nil {
			return nil, fmt.Errorf("Could not read escrow %s from the node: %s", canonical, escrowNodeFailure(err))
		}
		if live == nil {
			return nil, disagree(fmt.Sprintf("Koios lists %s as its live continuation, the node does not list it (one of them is behind)", chosen.ref))
		}
	} else if live == nil {
		return nil, disagree("Koios says it is unspent, the node does not list it (one of them is behind)")
	}

	address := live.Output.Address()
	datum := live.Output.Datum()
	if escrowScriptCredential(address) != root.credential || (exactAddress != "" && address.String() != exactAddress) || datum == nil || len(datum.Cbor()) == 0 {
		return nil, disagree(fmt.Sprintf("the node lists %s but not as an escrow output (no escrow payment credential or no inline datum)", chosen.ref))
	}
	if !chosen.datum.constr.Equal(datum.Data) {
		return nil, disagree(fmt.Sprintf("the datum the node holds at %s differs from the one Koios reports", chosen.ref))
	}
	if amount := live.Output.Amount(); !amount.IsInt64() || amount.Int64() != root.lovelace {
		return nil, disagree(fmt.Sprintf("the node holds %s lovelace at %s where Koios reports %d", amount, chosen.ref, root.lovelace))
	}
	return &escrowLive{utxo: *live, datum: chosen.datum}, nil
}

func resolvedEscrow(ref string, live common.Utxo, d escrowDatum, identity bool) (Escrow, error) {
	out := Escrow{
		Ref:            ref,
		Live:           live,
		Identity:       identity,
		Buyer:          d.fieldHex(escrowBuyer),
		Supplier:       d.fieldHex(escrowSupplier),
		State:          escrowStateNames[d.state],
		DeliverBy:      d.constr.Fields[escrowDeliverBy].(*data.Integer).Inner.Int64(),
		SubmittedAt:    d.submittedAt,
		HasSubmittedAt: d.hasSubmittedAt,
		Price:          d.price,
		BuyerBond:      d.buyerBond,
		SupplierBond:   d.supplierBond,
	}
	if identity {
		out.AgentID = d.fieldHex(escrowAgentID)
	}
	if d.refund != nil {
		if d.refund.pointer {
			out.refundPointer = true
			return out, nil
		}
		out.RefundAddress = d.refund.address.String()
		if d.refund.inline {
			var err error
			out.RefundDatum, err = escrowInlineRefund(live.Output.Datum().Cbor())
			if err != nil {
				return Escrow{}, fmt.Errorf("Could not read the inline refund datum of escrow %s.", ref)
			}
		}
	}
	return out, nil
}

func followEscrow(ctx context.Context, c *provider.Client, root escrowCandidate, lovelace int64, credential, exactAddress string, identity bool) (escrowCandidate, error) {
	prompt := root.datum.fieldHex(escrowPromptHash)
	if n := len(prompt) / 2; n < 1 || n > 128 {
		return escrowCandidate{}, fmt.Errorf("Escrow %s cannot be followed: its prompt hash is %d bytes, outside the 1 to 128 bytes the lookup supports; retrying will not change that.", root.ref, n)
	}
	candidates, err := readEscrowCandidates(ctx, c, root, lovelace, credential, exactAddress, prompt, identity)
	if err != nil {
		return escrowCandidate{}, fmt.Errorf("Could not read escrow %s: %w", root.ref, err)
	}
	if len(candidates) == 0 {
		return escrowCandidate{}, nil
	}

	var hashes []string
	for _, candidate := range candidates {
		if escrowSteps(root.datum, candidate.datum) > 0 {
			hashes = append(hashes, candidate.ref.hash)
		}
	}
	spentBy, err := readEscrowInputs(ctx, c, hashes, credential)
	if err != nil {
		return escrowCandidate{}, fmt.Errorf("Could not read escrow %s: %w", root.ref, err)
	}
	var middleHashes []string
	for _, candidate := range candidates {
		if escrowSteps(root.datum, candidate.datum) == 2 {
			for _, input := range spentBy[candidate.ref.hash] {
				middleHashes = append(middleHashes, input.hash)
			}
		}
	}
	middle, err := readEscrowInputs(ctx, c, middleHashes, credential)
	if err != nil {
		return escrowCandidate{}, fmt.Errorf("Could not read escrow %s: %w", root.ref, err)
	}

	var chosen escrowCandidate
	var genuine, unknown []escrowOutputRef
	for _, candidate := range candidates {
		steps := escrowSteps(root.datum, candidate.datum)
		if steps == 0 {
			continue
		}
		inputs, known := spentBy[candidate.ref.hash]
		linked := false
		if known && steps == 1 {
			linked = slices.Contains(inputs, root.ref)
		}
		if steps == 2 {
			for _, input := range inputs {
				behind, found := middle[input.hash]
				known = known && found
				if slices.Contains(behind, root.ref) {
					linked = true
					break
				}
			}
		}
		if linked {
			chosen = candidate
			genuine = append(genuine, candidate.ref)
		} else if !known {
			unknown = append(unknown, candidate.ref)
		}
	}
	switch len(genuine) {
	case 0:
		if len(unknown) != 0 {
			return escrowCandidate{}, fmt.Errorf("Cannot tell which UTxO carries escrow %s on: Koios does not know the transaction behind %s yet; retry in a few seconds.", root.ref, nameEscrowRefs(unknown))
		}
		refs := make([]escrowOutputRef, 0, len(candidates))
		for _, candidate := range candidates {
			refs = append(refs, candidate.ref)
		}
		return escrowCandidate{}, fmt.Errorf("None of %s descends from escrow %s by the spend chain, though they carry its fields; refusing to treat any of them as the escrow.", nameEscrowRefs(refs), root.ref)
	case 1:
		if changed := chosen.datum.changedFields(root.datum); len(changed) != 0 {
			return escrowCandidate{}, fmt.Errorf("UTxO %s follows escrow %s along the spend chain, but its datum differs from that escrow's in %s, which Claim and Submit leave unchanged; refusing to build on it.", chosen.ref, root.ref, strings.Join(changed, ", "))
		}
		return chosen, nil
	default:
		return escrowCandidate{}, fmt.Errorf("More than one UTxO descends from escrow %s by the spend chain (%s); refusing to choose between them.", root.ref, nameEscrowRefs(genuine))
	}
}

func escrowSteps(root, candidate escrowDatum) int {
	if root.state <= escrowSubmitted && candidate.state <= escrowSubmitted {
		return max(0, candidate.state-root.state)
	}
	return 0
}

func nameEscrowRefs(refs []escrowOutputRef) string {
	text := make([]string, len(refs))
	for i, ref := range refs {
		text[i] = ref.String()
	}
	slices.Sort(text)
	if len(text) <= 5 {
		return strings.Join(text, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(text[:5], ", "), len(text)-5)
}

// Reference returns the live reference UTxO only if it holds the compiled
// Plutus V3 validator for this escrow layout.
func Reference(ctx context.Context, c *provider.Client, d *deployment.Deployment, identity bool) (common.Utxo, error) {
	configuredRef, expectedHash := legacyEscrowReference, legacyEscrowHash
	if identity {
		if d == nil {
			return common.Utxo{}, fmt.Errorf("An identity-marketplace escrow needs the identity deployment. %s", escrowNotConfigured)
		}
		if d.EscrowRef == "" {
			return common.Utxo{}, fmt.Errorf("%s is not set: it names the UTxO that holds the escrow reference script, a value published with the deployment.", identityEscrowRefEnv)
		}
		configuredRef, expectedHash = d.EscrowRef, d.EscrowHash
	}
	ref, ok := parseEscrowRef(configuredRef)
	if !ok {
		return common.Utxo{}, fmt.Errorf("Invalid %s: expected <64-hex txid>#<index>", identityEscrowRefEnv)
	}
	at := ref.String()
	if identity {
		at += " (" + identityEscrowRefEnv + ")"
	}
	u, err := readEscrowNodeRef(ctx, c, ref)
	if err != nil {
		return common.Utxo{}, fmt.Errorf("Could not read the escrow reference script %s from the node: %s", at, escrowNodeFailure(err))
	}
	var reference common.Script
	if u != nil {
		reference = u.Output.ScriptRef()
	}
	if reference == nil {
		if !identity {
			return common.Utxo{}, fmt.Errorf("Escrow reference script %s not found; the marketplace needs to republish it.", at)
		}
		if u == nil {
			return common.Utxo{}, fmt.Errorf("The escrow reference script %s is not an unspent output on the node.", at)
		}
		return common.Utxo{}, fmt.Errorf("The escrow reference script %s holds no script.", at)
	}
	script, ok := reference.(common.PlutusV3Script)
	if !ok || len(script) == 0 {
		return common.Utxo{}, fmt.Errorf("The escrow reference script %s is not a Plutus V3 script.", at)
	}
	if actual := script.Hash().String(); actual != expectedHash {
		return common.Utxo{}, fmt.Errorf("The escrow reference script %s holds script %s, not %s.", at, actual, expectedHash)
	}
	return *u, nil
}

func readEscrowNodeRef(ctx context.Context, c *provider.Client, ref escrowOutputRef) (*common.Utxo, error) {
	rows, err := c.ByRef(ctx, []string{ref.String()})
	if err != nil {
		return nil, err
	}
	var found *common.Utxo
	for i := range rows {
		u := &rows[i]
		if u.Id == nil || u.Id.Index() != ref.index || u.Id.Id().String() != ref.hash {
			continue
		}
		if found != nil || u.Output == nil {
			observe.Fail(ctx)
			return nil, errors.New("Ogmios request failed (queryLedgerState/utxo): invalid response")
		}
		found = u
	}
	return found, nil
}
