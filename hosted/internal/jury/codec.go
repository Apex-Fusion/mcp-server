package jury

import (
	"encoding/hex"
	"fmt"
	"math/bits"
	"slices"
	"strconv"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/plutigo/data"

	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
)

const (
	jurorPrefix     = "6a72725f"
	casePrefix      = "6361735f"
	claimPrefix     = "636c6d5f"
	challengePrefix = "63686c5f"
	maxSafeInteger  = 1<<53 - 1
)

type Vote string

const (
	claimerWins  Vote = "ClaimerWins"
	auditorWins  Vote = "AuditorWins"
	inconclusive Vote = "Inconclusive"
)

var votes = [...]Vote{claimerWins, auditorWins, inconclusive}

type OpenVote struct {
	Case      string `json:"case"`
	RevealEnd int64  `json:"reveal_end"`
}

type JurorDatum struct {
	Agent, Owner, PromptHash string
	RegisteredAt             int64
	ExitAfter                *int64
	Open                     []OpenVote
}

type ballot struct {
	Agent, Juror, Commit string
	Status               string
	Vote                 Vote
}

type tally struct {
	Claimer      int64 `json:"claimer"`
	Auditor      int64 `json:"auditor"`
	Inconclusive int64 `json:"inconclusive"`
}

func (t tally) revealed() int64 { return t.Claimer + t.Auditor + t.Inconclusive }

type CaseDatum struct {
	Challenge, Claim, ChallengeOut, ClaimOut  string
	Claimer, Auditor, ClaimHash, EvidenceHash string
	Deadline, OpenedAt, CommitEnd, RevealEnd  int64
	RefundTo                                  p.Data
	Fee                                       int64
	Ballots                                   []ballot
	Tally                                     tally
	State                                     string
	Share                                     int64
}

type JuryParams struct {
	IdentityHash, M1Claim, M1Challenge                           string
	Treasury                                                     p.Data
	BondMin, Slash, JurorFloor                                   int64
	EligibilityDelay, ExitNotice, CommitWindow, RevealWindow     int64
	ResolveMargin, ClaimPeriod, Quorum, MajorityNum, MajorityDen int64
}

var juryParamFields = [...]string{
	"identity_hash", "m1_claim", "m1_challenge", "treasury", "bond_min", "slash", "juror_floor", "eligibility_delay",
	"exit_notice", "commit_window", "reveal_window", "resolve_margin", "claim_period", "quorum", "majority_num", "majority_den",
}

func (j JuryParams) numbers() [12]int64 {
	return [12]int64{j.BondMin, j.Slash, j.JurorFloor, j.EligibilityDelay, j.ExitNotice, j.CommitWindow, j.RevealWindow,
		j.ResolveMargin, j.ClaimPeriod, j.Quorum, j.MajorityNum, j.MajorityDen}
}

// A codec reports the first malformed field. Callers can decode siblings
// without unwinding the constructor at every scalar check.
type codec struct{ err error }

func (c *codec) fail(path string, err error) {
	if c.err == nil && err != nil {
		c.err = fmt.Errorf("%s: %w", path, err)
	}
}

func (c *codec) fields(v p.Data, path string, tag uint, n int) []p.Data {
	if c.err == nil {
		actual, fields, err := p.Tag(v)
		switch {
		case err != nil:
			c.fail(path, err)
		case actual != tag:
			c.fail(path, fmt.Errorf("expected constructor %d, got %d", tag, actual))
		case len(fields) != n:
			c.fail(path, fmt.Errorf("expected %d fields, got %d", n, len(fields)))
		default:
			return fields
		}
	}
	return nil
}

func (c *codec) tag(v p.Data, path string, count uint) uint {
	if c.err != nil {
		return 0
	}
	tag, _, err := p.Tag(v)
	if err == nil && tag >= count {
		err = fmt.Errorf("unknown constructor %d (expected 0..%d)", tag, count-1)
	}
	c.fail(path, err)
	if err != nil {
		return 0
	}
	return tag
}

func (c *codec) hex(v p.Data, path string, bytes int) string {
	if c.err != nil {
		return ""
	}
	value, err := p.Hex(v, bytes)
	c.fail(path, err)
	return value
}

func (c *codec) bytes(value, path string, size int) p.Data {
	if c.err != nil {
		return nil
	}
	b, err := hex.DecodeString(value)
	if err != nil {
		c.fail(path, fmt.Errorf("expected hex"))
	} else if size >= 0 && len(b) != size {
		c.fail(path, fmt.Errorf("expected %d bytes, got %d", size, len(b)))
	}
	return &data.ByteString{Inner: b}
}

func (c *codec) integer(v p.Data, path string, safe bool) int64 {
	if c.err != nil {
		return 0
	}
	n, err := p.Number(v)
	if err == nil && (n < 0 || safe && n > maxSafeInteger) {
		err = fmt.Errorf("integer %d outside the range of this field", n)
	}
	c.fail(path, err)
	return n
}

func (c *codec) items(v p.Data, path string) []p.Data {
	if c.err != nil {
		return nil
	}
	items, err := p.Items(v)
	c.fail(path, err)
	return items
}

func (c *codec) option(v p.Data, path string) p.Data {
	if c.err != nil {
		return nil
	}
	value, err := p.Unwrap(v)
	c.fail(path, err)
	return value
}

func (c *codec) ref(v p.Data, path string) string {
	f := c.fields(v, path, 0, 2)
	if f == nil {
		return ""
	}
	hash := c.hex(f[0], path+".transaction_id", 32)
	index := c.integer(f[1], path+".output_index", true)
	return hash + "#" + strconv.FormatInt(index, 10)
}

func (c *codec) refData(ref, path string) p.Data {
	if c.err != nil {
		return nil
	}
	v, err := p.OutRef(ref)
	c.fail(path, err)
	return v
}

func (c *codec) address(v p.Data, path string) p.Data {
	f := c.fields(v, path, 0, 2)
	if f == nil {
		return nil
	}
	_ = c.credential(f[0], path+".payment_credential")
	if stake := c.option(f[1], path+".stake_credential"); stake != nil {
		name := path + ".stake_credential"
		if c.tag(stake, name, 2) == 0 {
			if fs := c.fields(stake, name, 0, 1); fs != nil {
				_ = c.credential(fs[0], name)
			}
		} else if fs := c.fields(stake, name, 1, 3); fs != nil {
			c.integer(fs[0], name+".slot_number", false)
			c.integer(fs[1], name+".transaction_index", false)
			c.integer(fs[2], name+".certificate_index", false)
		}
	}
	return v
}

func (c *codec) vote(v p.Data, path string) Vote {
	idx := c.tag(v, path, uint(len(votes)))
	c.fields(v, path, idx, 0)
	return votes[idx]
}

func (c *codec) voteData(v Vote, path string) p.Data {
	i := slices.Index(votes[:], v)
	if i < 0 {
		c.fail(path, fmt.Errorf("unknown vote %s", v))
		return nil
	}
	return p.Constr(uint(i))
}

func decodeData(raw []byte) (p.Data, error) {
	v, err := p.Decode(raw)
	if err != nil {
		return nil, fmt.Errorf("cbor: not Plutus Data")
	}
	return v, nil
}

func (c *codec) encode(v p.Data) ([]byte, error) {
	if c.err != nil {
		return nil, c.err
	}
	return p.Encode(v)
}

func decodeJuryDatum(raw []byte) (j *JurorDatum, k *CaseDatum, err error) {
	v, err := decodeData(raw)
	if err == nil {
		var d codec
		if d.tag(v, "datum", 2) == 0 {
			j = decodeJuror(&d, v)
		} else {
			k = decodeCase(&d, v)
		}
		err = d.err
	}
	if err != nil {
		return nil, nil, fmt.Errorf("decodeJuryDatum: %w", err)
	}
	return j, k, nil
}

func decodeJuror(c *codec, v p.Data) *JurorDatum {
	f := c.fields(v, "juror", 0, 6)
	if f == nil {
		return nil
	}
	j := JurorDatum{
		Agent: c.hex(f[0], "juror.agent", 32), Owner: c.hex(f[1], "juror.owner", 28),
		PromptHash: c.hex(f[2], "juror.prompt_hash", 32), RegisteredAt: c.integer(f[3], "juror.registered_at", true),
	}
	if exit := c.option(f[4], "juror.exit_after"); exit != nil {
		t := c.integer(exit, "juror.exit_after", true)
		j.ExitAfter = &t
	}
	items := c.items(f[5], "juror.open")
	j.Open = make([]OpenVote, len(items))
	for i, item := range items {
		q := fmt.Sprintf("juror.open[%d]", i)
		fields := c.fields(item, q, 0, 2)
		if fields == nil {
			break
		}
		j.Open[i] = OpenVote{Case: c.hex(fields[0], q+".case", 32), RevealEnd: c.integer(fields[1], q+".reveal_end", true)}
	}
	return &j
}

func encodeJurorDatum(j JurorDatum) (common.Datum, error) {
	var c codec
	items := make([]p.Data, len(j.Open))
	for i, o := range j.Open {
		items[i] = p.Constr(0, c.bytes(o.Case, fmt.Sprintf("juror.open[%d].case", i), 32), p.Int(o.RevealEnd))
	}
	var exit p.Data
	if j.ExitAfter != nil {
		exit = p.Int(*j.ExitAfter)
	}
	return c.datum(p.Constr(0, c.bytes(j.Agent, "juror.agent", 32), c.bytes(j.Owner, "juror.owner", 28),
		c.bytes(j.PromptHash, "juror.prompt_hash", 32), p.Int(j.RegisteredAt), p.Option(exit), &data.List{Items: items}))
}

var ballotStatuses = [...]string{"Committed", "Revealed", "Paid"}

func decodeCase(c *codec, v p.Data) *CaseDatum {
	f := c.fields(v, "case", 1, 17)
	if f == nil {
		return nil
	}
	k := CaseDatum{
		Challenge: c.hex(f[0], "case.challenge", 32), Claim: c.hex(f[1], "case.claim", 32),
		ChallengeOut: c.ref(f[2], "case.challenge_out"), ClaimOut: c.ref(f[3], "case.claim_out"),
		Claimer: c.hex(f[4], "case.claimer", 32), Auditor: c.hex(f[5], "case.auditor", 32),
		ClaimHash: c.hex(f[6], "case.claim_hash", 32), EvidenceHash: c.hex(f[7], "case.evidence_hash", 32),
		Deadline: c.integer(f[8], "case.deadline", true), OpenedAt: c.integer(f[9], "case.opened_at", true),
		CommitEnd: c.integer(f[10], "case.commit_end", true), RevealEnd: c.integer(f[11], "case.reveal_end", true),
		RefundTo: c.address(f[12], "case.refund_to"), Fee: c.integer(f[13], "case.fee", false), State: "Open",
	}
	items := c.items(f[14], "case.ballots")
	k.Ballots = make([]ballot, len(items))
	for i, item := range items {
		q := fmt.Sprintf("case.ballots[%d]", i)
		fields := c.fields(item, q, 0, 4)
		if fields == nil {
			break
		}
		idx := c.tag(fields[3], q+".status", uint(len(ballotStatuses)))
		b := ballot{Status: ballotStatuses[idx]}
		size := 0
		if idx == 0 {
			size = 32
			c.fields(fields[3], q+".status", 0, 0)
		} else if st := c.fields(fields[3], q+".status", idx, 1); st != nil {
			b.Vote = c.vote(st[0], q+".status.vote")
		}
		b.Agent, b.Juror, b.Commit = c.hex(fields[0], q+".agent", 32), c.hex(fields[1], q+".juror", 32), c.hex(fields[2], q+".commit", size)
		k.Ballots[i] = b
	}
	if t := c.fields(f[15], "case.tally", 0, 3); t != nil {
		k.Tally = tally{c.integer(t[0], "case.tally.claimer", true), c.integer(t[1], "case.tally.auditor", true), c.integer(t[2], "case.tally.inconclusive", true)}
	}
	if c.tag(f[16], "case.state", 2) == 0 {
		c.fields(f[16], "case.state", 0, 0)
	} else if state := c.fields(f[16], "case.state", 1, 1); state != nil {
		k.State, k.Share = "Settling", c.integer(state[0], "case.state.share", false)
	}
	return &k
}

func encodeCaseDatum(k CaseDatum) (common.Datum, error) {
	var c codec
	items := make([]p.Data, len(k.Ballots))
	for i, b := range k.Ballots {
		q := fmt.Sprintf("case.ballots[%d]", i)
		idx := slices.Index(ballotStatuses[:], b.Status)
		var status p.Data
		size := 0
		switch idx {
		case -1:
			c.fail(q+".status", fmt.Errorf("unknown status %s", b.Status))
		case 0:
			status, size = p.Constr(0), 32
		default:
			status = p.Constr(uint(idx), c.voteData(b.Vote, q+".status.vote"))
		}
		items[i] = p.Constr(0, c.bytes(b.Agent, q+".agent", 32), c.bytes(b.Juror, q+".juror", 32), c.bytes(b.Commit, q+".commit", size), status)
	}
	state := p.Constr(0)
	switch k.State {
	case "Open":
	case "Settling":
		state = p.Constr(1, p.Int(k.Share))
	default:
		c.fail("case.state", fmt.Errorf("unknown state %s", k.State))
	}
	return c.datum(p.Constr(1, c.bytes(k.Challenge, "case.challenge", 32), c.bytes(k.Claim, "case.claim", 32),
		c.refData(k.ChallengeOut, "case.challenge_out"), c.refData(k.ClaimOut, "case.claim_out"),
		c.bytes(k.Claimer, "case.claimer", 32), c.bytes(k.Auditor, "case.auditor", 32), c.bytes(k.ClaimHash, "case.claim_hash", 32),
		c.bytes(k.EvidenceHash, "case.evidence_hash", 32), p.Int(k.Deadline), p.Int(k.OpenedAt), p.Int(k.CommitEnd), p.Int(k.RevealEnd),
		c.address(k.RefundTo, "case.refund_to"), p.Int(k.Fee), &data.List{Items: items},
		p.Constr(0, p.Int(k.Tally.Claimer), p.Int(k.Tally.Auditor), p.Int(k.Tally.Inconclusive)), state))
}

func decodeJuryParams(raw []byte) (JuryParams, error) {
	v, err := decodeData(raw)
	if err != nil {
		return JuryParams{}, fmt.Errorf("decodeJuryParams: %w", err)
	}
	var c codec
	f := c.fields(v, "params", 0, len(juryParamFields))
	if f == nil {
		return JuryParams{}, fmt.Errorf("decodeJuryParams: %w", c.err)
	}
	j := JuryParams{IdentityHash: c.hex(f[0], "params.identity_hash", 28), M1Claim: c.hex(f[1], "params.m1_claim", 28),
		M1Challenge: c.hex(f[2], "params.m1_challenge", 28), Treasury: c.address(f[3], "params.treasury")}
	for i, dst := range [...]*int64{&j.BondMin, &j.Slash, &j.JurorFloor, &j.EligibilityDelay, &j.ExitNotice, &j.CommitWindow, &j.RevealWindow,
		&j.ResolveMargin, &j.ClaimPeriod, &j.Quorum, &j.MajorityNum, &j.MajorityDen} {
		*dst = c.integer(f[i+4], "params."+juryParamFields[i+4], i >= 3)
	}
	if c.err != nil {
		return JuryParams{}, fmt.Errorf("decodeJuryParams: %w", c.err)
	}
	return j, nil
}

func encodeJuryParams(j JuryParams) ([]byte, error) {
	var c codec
	var f [len(juryParamFields)]p.Data
	f[0] = c.bytes(j.IdentityHash, "params.identity_hash", 28)
	f[1] = c.bytes(j.M1Claim, "params.m1_claim", 28)
	f[2] = c.bytes(j.M1Challenge, "params.m1_challenge", 28)
	f[3] = c.address(j.Treasury, "params.treasury")
	for i, n := range j.numbers() {
		f[i+4] = p.Int(n)
	}
	return c.encode(p.Constr(0, f[:]...))
}

func juryParamsProblems(j JuryParams) []string {
	var problems []string
	for i, n := range j.numbers() {
		if n <= 0 {
			problems = append(problems, juryParamFields[i+4]+" must be positive")
		}
	}
	if j.BondMin < j.JurorFloor || j.BondMin-j.JurorFloor < j.Slash {
		problems = append(problems, "bond_min must be at least juror_floor + slash")
	}
	if !(j.MajorityNum < j.MajorityDen && j.MajorityDen < 2*j.MajorityNum) {
		problems = append(problems, "majority_num < majority_den < 2 * majority_num must hold")
	}
	return problems
}

func seedTokenName(prefix, ref string) (string, error) {
	v, err := p.OutRef(ref)
	if err != nil {
		return "", err
	}
	raw, err := p.Encode(v)
	if err != nil {
		return "", err
	}
	sum := common.Blake2b256Hash(raw)
	return prefix + hex.EncodeToString(sum[:28]), nil
}

func commitHash(caseToken, agent string, vote Vote, salt, recordHash string) (string, error) {
	idx := slices.Index(votes[:], vote)
	if idx < 0 {
		return "", fmt.Errorf("commitHash: the preimage must be 129 bytes with a known vote")
	}
	var preimage [129]byte
	for _, part := range [...]struct {
		value, name string
		at          int
	}{
		{caseToken, "case", 0}, {agent, "agent", 32}, {salt, "salt", 65}, {recordHash, "record_hash", 97},
	} {
		if len(part.value) != 64 {
			return "", fmt.Errorf("%s: expected 32 bytes", part.name)
		}
		if _, err := hex.Decode(preimage[part.at:part.at+32], []byte(part.value)); err != nil {
			return "", fmt.Errorf("%s: expected hex", part.name)
		}
	}
	preimage[64] = byte(idx)
	return common.Blake2b256Hash(preimage[:]).String(), nil
}

func outcome(t tally, j JuryParams) Vote {
	n := t.revealed()
	if n < j.Quorum {
		return inconclusive
	}
	hi, lo := bits.Mul64(uint64(n), uint64(j.MajorityNum))
	wins := func(v int64) bool {
		a, b := bits.Mul64(uint64(v), uint64(j.MajorityDen))
		return a > hi || a == hi && b >= lo
	}
	if wins(t.Claimer) {
		return claimerWins
	}
	if wins(t.Auditor) {
		return auditorWins
	}
	return inconclusive
}

func (c *codec) datum(v p.Data) (common.Datum, error) {
	if c.err != nil {
		return common.Datum{}, c.err
	}
	raw, err := p.Encode(v)
	if err != nil {
		return common.Datum{}, err
	}
	var d common.Datum
	d.Data = v
	d.SetCbor(raw)
	return d, nil
}

func voidRedeemer(tag uint) (common.Datum, error) {
	var c codec
	return c.datum(p.Constr(tag))
}
