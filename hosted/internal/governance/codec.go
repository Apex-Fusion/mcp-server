package governance

import (
	"encoding/hex"
	"fmt"
	"math"
	"math/big"
	"strings"
	"unicode/utf8"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/plutigo/data"

	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
)

const (
	maxSafeInteger     = 1<<53 - 1
	maxTime            = 253_402_300_799_999
	proposalPrefix     = "70726f705f" // prop_
	critiquePrefix     = "637269745f" // crit_
	endorsePrefix      = "67656e645f" // gend_
	activityPrefix     = "706163745f" // pact_
	activityRecordName = "activity"
	paramsRecordName   = "params"
)

var (
	proposalTypes  = [...]string{"ParameterChange", "TreasurySpend", "ProtocolUpgrade", "GameActivation", "GeneralSuggestion"}
	proposalStates = [...]string{"Open", "Amended", "Adopted", "Rejected", "Expired", "Withdrawn"}
	critiqueTypes  = [...]string{"Supportive", "Opposing", "Amendment"}
)

type outputRef struct {
	hash  string
	index int64
}

func (r outputRef) String() string { return fmt.Sprintf("%s#%d", r.hash, r.index) }
func (r outputRef) data() p.Data   { return p.Constr(0, p.Bytes(r.hash), p.Int(r.index)) }

type credential struct {
	script bool
	hash   string
}

func (c credential) data() p.Data {
	var tag uint
	if c.script {
		tag = 1
	}
	return p.Constr(tag, p.Bytes(c.hash))
}

type proposalType struct {
	name             string
	text             string // Parameter name, recipient description or upgrade hash, as hex.
	amount, proposed *big.Int
}

func (t proposalType) data() p.Data {
	switch t.name {
	case "ParameterChange":
		return p.Constr(0, p.Bytes(t.text), data.NewInteger(t.amount), data.NewInteger(t.proposed))
	case "TreasurySpend":
		return p.Constr(1, data.NewInteger(t.amount), p.Bytes(t.text))
	case "ProtocolUpgrade":
		return p.Constr(2, p.Bytes(t.text))
	case "GameActivation":
		return p.Constr(3, data.NewInteger(t.amount))
	default: // GeneralSuggestion
		return p.Constr(4)
	}
}

type proposalDatum struct {
	proposer, hash, uri string
	credential          credential
	kind                proposalType
	stake, at, review   int64
	emergency           bool
	amendments          int64
	incorporated        []outputRef
	state, stateHash    string
}

func (d proposalDatum) priority() string {
	if d.emergency {
		return "Emergency"
	}
	return "Standard"
}

func (d proposalDatum) data() p.Data {
	critiques := make([]p.Data, len(d.incorporated))
	for i, ref := range d.incorporated {
		critiques[i] = ref.data()
	}
	var state p.Data
	for i, name := range proposalStates {
		if name == d.state {
			if i >= 1 && i <= 3 {
				state = p.Constr(uint(i), p.Bytes(d.stateHash))
			} else {
				state = p.Constr(uint(i))
			}
			break
		}
	}
	return p.Constr(0, p.Bytes(d.proposer), d.credential.data(), p.Bytes(d.hash), d.kind.data(), p.Bytes(d.uri),
		p.Int(d.stake), p.Int(d.at), p.Int(d.review), p.Bool(d.emergency), p.Int(d.amendments), p.List(critiques...), state)
}

type critiqueDatum struct {
	critic, hash, uri, kind, suggested string
	credential                         credential
	proposal                           outputRef
	stake, at                          int64
	incorporated                       bool
}

func (d critiqueDatum) data() p.Data {
	kind := p.Constr(0)
	switch d.kind {
	case "Opposing":
		kind = p.Constr(1)
	case "Amendment":
		kind = p.Constr(2, p.Bytes(d.suggested))
	}
	return p.Constr(0, p.Bytes(d.critic), d.credential.data(), d.proposal.data(), p.Bytes(d.hash), p.Bytes(d.uri),
		kind, p.Int(d.stake), p.Int(d.at), p.Bool(d.incorporated))
}

type endorsementDatum struct {
	endorser   string
	credential credential
	proposal   outputRef
	stake, at  int64
}

func (d endorsementDatum) data() p.Data {
	return p.Constr(0, p.Bytes(d.endorser), d.credential.data(), d.proposal.data(), p.Int(d.stake), p.Int(d.at))
}

type activityDatum struct {
	agent, next string
	credential  credential
	count, last int64
}

func (d activityDatum) data() p.Data {
	return p.Constr(0, p.Bytes(d.agent), d.credential.data(), p.Int(d.count), p.Int(d.last), p.Bytes(d.next))
}

const (
	minProposalStake = 0
	minCritiqueStake = 1
	minEndorsement   = 2
	minReviewWindow  = 3
	maxReviewWindow  = 4
	maxActive        = 6
	proposalCooldown = 7
	maxTreasury      = 14
	emergencyFactor  = 15
	emergencyWindow  = 16
)

var parameterNames = [...]string{
	"minProposalStake", "minCritiqueStake", "minGovernanceEndorsement", "minReviewWindow", "maxReviewWindow", "maxAmendments",
	"maxActiveProposals", "proposalCooldown", "proposerRewardShare", "criticRewardShare", "protocolFeeRate", "minAdoptionReward",
	"maxAdoptionReward", "maxIncorporatedCritiques", "maxTreasuryRequest", "emergencyStakeMultiplier", "emergencyReviewWindow",
	"paramExecutionDelay", "minPredictionPool", "credibilityPoolLowThreshold", "credibilityPoolCriticalThreshold",
}

type parameters [len(parameterNames)]*big.Int
type crossRefs [5]string

func decodeDatum[T any](d p.Data, codec string, read func(*datumReader, p.Data) T) (T, error) {
	r := datumReader{}
	v := read(&r, d)
	if r.err != nil {
		return v, fmt.Errorf("%s: %w", codec, r.err)
	}
	return v, nil
}

// The reader records the first bad field in on-chain order. Size checks come
// before indexing an untrusted constructor.
type datumReader struct{ err error }

func (r *datumReader) fields(d p.Data, path string, index uint, count int) []p.Data {
	if r.err != nil {
		return nil
	}
	tag, fields, err := p.Tag(d)
	switch {
	case err != nil:
		r.err = fmt.Errorf("%s: expected a constructor", path)
	case tag != index:
		r.err = fmt.Errorf("%s: expected constructor %d, got %d", path, index, tag)
	case len(fields) != count:
		r.err = fmt.Errorf("%s: expected %d fields, got %d", path, count, len(fields))
	default:
		return fields
	}
	return nil
}

func (r *datumReader) variant(d p.Data, path string, sizes ...int) (uint, []p.Data) {
	if r.err != nil {
		return 0, nil
	}
	tag, _, err := p.Tag(d)
	if err != nil {
		r.err = fmt.Errorf("%s: expected a constructor", path)
		return 0, nil
	}
	if tag >= uint(len(sizes)) {
		r.err = fmt.Errorf("%s: unknown constructor %d (expected 0..%d)", path, tag, len(sizes)-1)
		return 0, nil
	}
	return tag, r.fields(d, path, tag, sizes[tag])
}

func (r *datumReader) bytes(d p.Data, path string, size int) string {
	if r.err != nil {
		return ""
	}
	s, err := p.Hex(d, size)
	if err != nil {
		r.err = fmt.Errorf("%s: %w", path, err)
	}
	return s
}

func (r *datumReader) integer(d p.Data, path string) *big.Int {
	if r.err != nil {
		return nil
	}
	n, ok := d.(*data.Integer)
	if !ok || n.Inner == nil {
		r.err = fmt.Errorf("%s: expected an integer", path)
		return nil
	}
	return n.Inner
}

func (r *datumReader) bounded(d p.Data, path string, upper int64, safe bool) int64 {
	n := r.integer(d, path)
	if n == nil {
		return 0
	}
	if n.Sign() < 0 || !n.IsInt64() || n.Int64() > upper {
		r.err = fmt.Errorf("%s: integer %s outside [0, %d]", path, n, upper)
		return 0
	}
	if safe && n.Int64() > maxSafeInteger {
		r.err = fmt.Errorf("%s: integer outside the safe range of this tool", path)
		return 0
	}
	return n.Int64()
}

func (r *datumReader) credential(d p.Data, path string) credential {
	tag, f := r.variant(d, path, 1, 1)
	if r.err != nil {
		return credential{}
	}
	return credential{script: tag == 1, hash: r.bytes(f[0], path+".hash", 28)}
}

func (r *datumReader) ref(d p.Data, path string) outputRef {
	f := r.fields(d, path, 0, 2)
	if r.err != nil {
		return outputRef{}
	}
	return outputRef{r.bytes(f[0], path+".transaction_id", 32), r.bounded(f[1], path+".output_index", math.MaxInt64, true)}
}

func (r *datumReader) refs(d p.Data, path string) []outputRef {
	if r.err != nil {
		return nil
	}
	items, err := p.Items(d)
	if err != nil {
		r.err = fmt.Errorf("%s: %w", path, err)
		return nil
	}
	refs := make([]outputRef, len(items))
	for i, v := range items {
		refs[i] = r.ref(v, fmt.Sprintf("%s[%d]", path, i))
		if r.err != nil {
			break
		}
	}
	return refs
}

func (r *datumReader) proposalType(d p.Data) proposalType {
	const path = "proposal.proposal_type"
	tag, f := r.variant(d, path, 3, 2, 1, 1, 0)
	if r.err != nil {
		return proposalType{}
	}
	t := proposalType{name: proposalTypes[tag]}
	switch tag {
	case 0:
		t.text = r.bytes(f[0], path+".param_name", -1)
		t.amount = r.integer(f[1], path+".current_value")
		t.proposed = r.integer(f[2], path+".proposed_value")
	case 1:
		t.amount = r.integer(f[0], path+".amount")
		t.text = r.bytes(f[1], path+".recipient_description", -1)
	case 2:
		t.text = r.bytes(f[0], path+".upgrade_description_hash", -1)
	case 3:
		t.amount = r.integer(f[0], path+".game_id")
	}
	return t
}

func decodeProposal(d p.Data) (proposalDatum, error) {
	return decodeDatum(d, "decodeProposalDatum", func(r *datumReader, d p.Data) proposalDatum {
		f := r.fields(d, "proposal", 0, 12)
		if r.err != nil {
			return proposalDatum{}
		}
		priority, _ := r.variant(f[8], "proposal.priority", 0, 0)
		v := proposalDatum{
			proposer: r.bytes(f[0], "proposal.proposer_did", -1), credential: r.credential(f[1], "proposal.proposer_credential"),
			hash: r.bytes(f[2], "proposal.proposal_hash", -1), kind: r.proposalType(f[3]), uri: r.bytes(f[4], "proposal.storage_uri", -1),
			stake: r.bounded(f[5], "proposal.stake_amount", math.MaxInt64, false), at: r.bounded(f[6], "proposal.submitted_at", maxTime, true),
			review: r.bounded(f[7], "proposal.review_window", math.MaxInt64, true), emergency: priority == 1,
			amendments: r.bounded(f[9], "proposal.amendment_count", math.MaxInt64, true), incorporated: r.refs(f[10], "proposal.incorporated_critiques"),
		}
		tag, state := r.variant(f[11], "proposal.state", 0, 1, 1, 1, 0, 0)
		v.state = proposalStates[tag]
		if len(state) == 1 {
			v.stateHash = r.bytes(state[0], "proposal.state.hash", -1)
		}
		return v
	})
}

func decodeCritique(d p.Data) (critiqueDatum, error) {
	return decodeDatum(d, "decodeCritiqueDatum", func(r *datumReader, d p.Data) critiqueDatum {
		f := r.fields(d, "critique", 0, 9)
		if r.err != nil {
			return critiqueDatum{}
		}
		v := critiqueDatum{critic: r.bytes(f[0], "critique.critic_did", -1), credential: r.credential(f[1], "critique.critic_credential"),
			proposal: r.ref(f[2], "critique.proposal_ref"), hash: r.bytes(f[3], "critique.critique_hash", -1), uri: r.bytes(f[4], "critique.storage_uri", -1)}
		tag, kind := r.variant(f[5], "critique.critique_type", 0, 0, 1)
		v.kind = critiqueTypes[tag]
		if len(kind) == 1 {
			v.suggested = r.bytes(kind[0], "critique.critique_type.suggested_change_hash", -1)
		}
		v.stake = r.bounded(f[6], "critique.stake_amount", math.MaxInt64, false)
		v.at = r.bounded(f[7], "critique.submitted_at", maxTime, true)
		inc, _ := r.variant(f[8], "critique.incorporated", 0, 0)
		v.incorporated = inc == 1
		return v
	})
}

func decodeEndorsement(d p.Data) (endorsementDatum, error) {
	return decodeDatum(d, "decodeEndorsementDatum", func(r *datumReader, d p.Data) endorsementDatum {
		f := r.fields(d, "endorsement", 0, 5)
		if r.err != nil {
			return endorsementDatum{}
		}
		return endorsementDatum{endorser: r.bytes(f[0], "endorsement.endorser_did", -1), credential: r.credential(f[1], "endorsement.endorser_credential"),
			proposal: r.ref(f[2], "endorsement.proposal_ref"), stake: r.bounded(f[3], "endorsement.stake_amount", math.MaxInt64, false), at: r.bounded(f[4], "endorsement.created_at", maxTime, true)}
	})
}

func decodeActivity(d p.Data) (activityDatum, error) {
	return decodeDatum(d, "decodeActivityDatum", func(r *datumReader, d p.Data) activityDatum {
		f := r.fields(d, "activity", 0, 5)
		if r.err != nil {
			return activityDatum{}
		}
		return activityDatum{agent: r.bytes(f[0], "activity.agent_did", -1), credential: r.credential(f[1], "activity.agent_credential"),
			count: r.bounded(f[2], "activity.active_proposal_count", math.MaxInt64, true), last: r.bounded(f[3], "activity.last_proposal_slot", maxTime, true),
			next: r.bytes(f[4], "activity.next_did", -1)}
	})
}

func decodeParameters(d p.Data) (parameters, error) {
	return decodeDatum(d, "decodeGovernanceParams", func(r *datumReader, d p.Data) (v parameters) {
		f := r.fields(d, "params", 0, len(v))
		for i, field := range f {
			v[i] = r.integer(field, "params."+parameterNames[i])
		}
		return v
	})
}

func decodeCrossRefs(d p.Data) (crossRefs, error) {
	return decodeDatum(d, "decodeCrossRefs", func(r *datumReader, d p.Data) (v crossRefs) {
		f := r.fields(d, "cross_refs", 0, len(v))
		for i, name := range [...]string{"proposalValidatorHash", "critiqueValidatorHash", "proposalMintHash", "critiqueMintHash", "endorsementValidatorHash"} {
			if r.err != nil {
				break
			}
			v[i] = r.bytes(f[i], "cross_refs."+name, 28)
		}
		return v
	})
}

func utf8Hex(s string) string { return hex.EncodeToString([]byte(s)) }
func textOf(s string) (string, bool) {
	b, err := hex.DecodeString(s)
	return strings.TrimPrefix(string(b), "\ufeff"), err == nil && utf8.Valid(b)
}

func tokenName(prefix string, payload []byte) string {
	hash := common.Blake2b256Hash(payload)
	return prefix + hex.EncodeToString(hash[:27])
}

// Only the serialise_data encoding of the seed is hashed, not a transaction
// input's ledger CBOR. For gend_ the raw endorser identifier comes first.
func refTokenName(prefix string, ref outputRef, agent string) string {
	raw, err := p.Encode(ref.data())
	if err != nil {
		panic(err) // An outputRef is built only from checked bytes and indexes.
	}
	if agent != "" {
		id, _ := hex.DecodeString(agent)
		raw = append(id, raw...)
	}
	return tokenName(prefix, raw)
}

func activityTokenName(agent string) string {
	id, _ := hex.DecodeString(agent)
	return tokenName(activityPrefix, id)
}
