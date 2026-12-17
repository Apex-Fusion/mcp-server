package cosign

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"unicode"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/delegation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
)

const maxTxHex = 32_768
const delegatorTip = "Sign the transaction with the key or keys of the delegator first (vector_signer_sign { txCbor }), then call this tool again with the signed transaction."

var forbiddenFields = [...]struct {
	key  uint
	text string
}{
	{5, "it has a withdrawals field"},
	{4, "it has a certificates field"},
	{19, "it has a voting procedures field"},
	{20, "it has a proposal procedures field"},
	{22, "it has a donation field"},
	{21, "it states the treasury value"},
}

var forbiddenMask = func() (mask uint32) {
	for _, field := range forbiddenFields {
		mask |= 1 << field.key
	}
	return mask
}()

var errNotTransaction = errors.New("txCbor does not decode as a transaction (expected the whole hex CBOR that vector_build_delegation_delegate returned).")

type txInputRole uint8

const (
	spend txInputRole = 1 << iota
	collateral
	reference
)

type delegateTx struct {
	hex, id      string
	wire         wireTransaction
	hash         common.Blake2b256
	grant        delegation.Datum
	need, signed []string
	counts       map[string]int
	refs         []string
	refRoles     map[string]txInputRole
	start, end   uint64
}

func did(id string) string { return "did:vector:" + id }

func trim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r)
	})
}

func notDelegate(msg string, args ...any) error {
	return fmt.Errorf("The transaction is not a Delegate transaction (Part 2 Section 5.2): %s.", fmt.Sprintf(msg, args...))
}

func readDelegate(txHex string, d *deployment.Deployment) (*delegateTx, error) {
	txHex = trim(txHex)
	if len(txHex) > maxTxHex {
		return nil, fmt.Errorf("txCbor is longer than %d hex characters (%d bytes, the most that the ledger accepts in a transaction).", maxTxHex, maxTxHex/2)
	}
	raw, err := hex.DecodeString(txHex)
	if err != nil {
		return nil, errNotTransaction
	}
	wire, ok := scanBody(raw)
	if !ok {
		return nil, errNotTransaction
	}
	var extra []string
	for _, field := range forbiddenFields {
		if wire.body.keys&(1<<field.key) != 0 {
			extra = append(extra, field.text)
		}
	}
	if len(extra) != 0 {
		return nil, notDelegate("it must do nothing but delegate (%s)", strings.Join(extra, "; "))
	}
	if !wire.scanTail() {
		return nil, errNotTransaction
	}
	var body conway.ConwayTransactionBody
	if err := body.UnmarshalCBOR(wire.bodyBytes()); err != nil {
		return nil, errNotTransaction
	}
	vkeys, err := wire.decodeWitnesses()
	if err != nil {
		return nil, errNotTransaction
	}

	minted := tokens(body.AssetMint())
	if len(minted) != 1 || minted[0].policy != d.DelegationHash || !minted[0].one() {
		described := "nothing"
		if len(minted) > 0 {
			parts := make([]string, len(minted))
			for i, t := range minted {
				parts[i] = fmt.Sprintf("%s of %.8s…%.8s", t.amount, t.policy, t.name)
			}
			slices.Sort(parts)
			described = strings.Join(parts, ", ")
		}
		return nil, notDelegate("it must mint exactly one token of the delegation policy, with quantity 1, and nothing else (found: %s)", described)
	}
	if !wire.valid {
		return nil, notDelegate("it must do nothing but delegate (it is marked invalid (is_valid is false), which the ledger refuses for a transaction whose scripts succeed)")
	}
	t := &delegateTx{hex: strings.ToLower(txHex), wire: wire, id: minted[0].name, start: body.TxValidityIntervalStart, end: body.Ttl}
	if err := t.readInputs(&body); err != nil {
		return nil, err
	}
	var outputIndex, nOutputs int
	for i := range body.TxOutputs {
		if body.TxOutputs[i].OutputAddress.String() == d.DelegationAddress {
			outputIndex = i
			nOutputs++
		}
	}
	if nOutputs != 1 {
		return nil, notDelegate("it must have exactly one output at the delegation address %s (found %d)", d.DelegationAddress, nOutputs)
	}
	output := &body.TxOutputs[outputIndex]
	held := tokens(output.Assets())
	if len(held) != 1 || held[0].policy != d.DelegationHash || held[0].name != t.id || !held[0].one() {
		return nil, notDelegate("the delegation output must hold the minted token %s (quantity 1) and AP3X only", t.id)
	}
	inline := output.Datum()
	if inline == nil {
		return nil, notDelegate("the delegation output has no inline datum")
	}
	t.grant, err = delegation.Decode(inline.Cbor())
	if err != nil {
		return nil, notDelegate("the datum of the delegation output does not decode as a delegation: %s", err)
	}
	if problems := delegation.Problems(t.grant); len(problems) != 0 {
		return nil, fmt.Errorf("The delegation in the transaction breaks the rules of Part 2 Sections 5.1 and 5.2: %s.", strings.Join(problems, "; "))
	}
	required := body.RequiredSigners()
	t.need = make([]string, len(required))
	for i, key := range required {
		t.need[i] = key.String()
	}
	if !slices.Contains(t.need, t.grant.DelegateKey) {
		return nil, notDelegate("the delegate key %s is not a required signer of the transaction, and the delegation contract needs it there", t.grant.DelegateKey)
	}
	t.hash = common.Blake2b256Hash(wire.bodyBytes())
	t.signed = make([]string, 0, len(vkeys)+1)
	t.counts = make(map[string]int, len(vkeys)+1)
	for _, w := range vkeys {
		key := common.Blake2b224Hash(w.Vkey).String()
		if !outbound.Verify(w.Vkey, w.Signature, t.hash[:]) {
			problem := fmt.Sprintf("The transaction carries a vkey witness of key %s whose signature does not verify over the body hash %s, so the ledger refuses it.", key, t.hash)
			if t.grant.Delegator.Type == "PrincipalKey" && key == t.grant.Delegator.Hash || key != t.grant.DelegateKey && slices.Contains(t.need, key) {
				problem += " The role of this key: " + t.role(key) + ". " + delegatorTip
			}
			return nil, errors.New(problem)
		}
		t.signed = append(t.signed, key)
		t.counts[key]++
	}
	return t, nil
}

type token struct {
	policy, name string
	amount       *big.Int
}

func (t token) one() bool { return t.amount != nil && t.amount.IsInt64() && t.amount.Int64() == 1 }

func tokens(value *common.MultiAsset[*big.Int]) []token {
	if value == nil {
		return nil
	}
	policies := value.Policies()
	out := make([]token, 0, len(policies))
	for _, policy := range policies {
		id := policy.String()
		for _, name := range value.Assets(policy) {
			out = append(out, token{id, hex.EncodeToString(name), value.Asset(policy, name)})
		}
	}
	return out
}

func (t *delegateTx) readInputs(body *conway.ConwayTransactionBody) error {
	spent, feeBond, read := body.TxInputs.Items(), body.TxCollateral.Items(), body.TxReferenceInputs.Items()
	n := len(spent) + len(feeBond) + len(read)
	t.refs = make([]string, 0, n)
	t.refRoles = make(map[string]txInputRole, n)
	add := func(ref string, role txInputRole) {
		if t.refRoles[ref] == 0 {
			t.refs = append(t.refs, ref)
		}
		t.refRoles[ref] |= role
	}
	for _, i := range spent {
		add(i.String(), spend)
	}
	for _, i := range feeBond {
		add(i.String(), collateral)
	}
	for _, i := range read {
		add(i.String(), reference)
	}
	for _, ref := range t.refs {
		if t.refRoles[ref]&(spend|reference) == spend|reference {
			return fmt.Errorf("The transaction spends the output %s and also reads it as a reference input, which the ledger refuses (protocol version 10).", ref)
		}
	}
	return nil
}

func (t *delegateTx) role(key string) string {
	d := t.grant
	if key == d.DelegateKey {
		return "delegate key (" + did(d.Delegate) + ")"
	}
	if d.Delegator.Type == "PrincipalKey" {
		if key == d.Delegator.Hash {
			return "principal key (delegator)"
		}
		return "required signer of the transaction"
	}
	return "required signer for the delegator " + did(d.Delegator.ID)
}

// readDelegate verifies every vkey witness. Here check the route's exact
// count, including the datum's principal key when the body omitted it.
func (t *delegateTx) checkDelegator() error {
	var faults []string
	check := func(key string) {
		var has string
		switch n := t.counts[key]; n {
		case 1:
			return
		case 0:
			has = "no vkey witness"
		default:
			has = fmt.Sprintf("%d vkey witnesses", n)
		}
		faults = append(faults, fmt.Sprintf("key %s, %s, has %s", key, t.role(key), has))
	}
	for _, key := range t.need {
		if key != t.grant.DelegateKey {
			check(key)
		}
	}
	if d := t.grant.Delegator; d.Type == "PrincipalKey" && (d.Hash == t.grant.DelegateKey || !slices.Contains(t.need, d.Hash)) {
		check(d.Hash)
	}
	if len(faults) != 0 {
		return fmt.Errorf("The transaction does not carry the signatures of the delegator side: %s. The route takes exactly one vkey witness of each key of the delegator side, and each one must verify over the body hash. %s", strings.Join(faults, "; "), delegatorTip)
	}
	return nil
}

func (t *delegateTx) witnessFrom(answer string) (common.VkeyWitness, error) {
	notWhole := errors.New("it is not the hex CBOR of a whole transaction")
	raw, err := hex.DecodeString(trim(answer))
	if err != nil {
		return common.VkeyWitness{}, notWhole
	}
	wire, ok := scanBody(raw)
	if !ok {
		return common.VkeyWitness{}, notWhole
	}
	// This also fixes the body hash. Do not decode the already checked body
	// again or take any part of it from the agent.
	if !bytes.Equal(wire.bodyBytes(), t.wire.bodyBytes()) {
		return common.VkeyWitness{}, errors.New("its body is not the body that was sent")
	}
	if !wire.scanTail() {
		return common.VkeyWitness{}, notWhole
	}
	all, err := wire.decodeWitnesses()
	if err != nil {
		return common.VkeyWitness{}, notWhole
	}
	var added common.VkeyWitness
	var matches int
	for _, w := range all {
		if common.Blake2b224Hash(w.Vkey).String() == t.grant.DelegateKey {
			added = w
			matches++
		}
	}
	switch {
	case matches == 0:
		return common.VkeyWitness{}, fmt.Errorf("it has no vkey witness of the delegate key %s (its vkey witnesses of other keys: %d)", t.grant.DelegateKey, len(all))
	case matches > 1:
		return common.VkeyWitness{}, fmt.Errorf("it has %d vkey witnesses of the delegate key; the route adds exactly one", matches)
	case !outbound.Verify(added.Vkey, added.Signature, t.hash[:]):
		return common.VkeyWitness{}, fmt.Errorf("the signature of the delegate key does not verify over the body hash %s", t.hash)
	default:
		return added, nil
	}
}
