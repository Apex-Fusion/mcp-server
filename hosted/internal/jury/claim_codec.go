package jury

import (
	"fmt"
	"slices"

	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
)

// Credential is a verification key or script hash in Module-1 data.
type Credential struct{ Type, Hash string }

var credentialTypes = [...]string{"VerificationKey", "Script"}

func (c *codec) credential(v p.Data, path string) Credential {
	idx := c.tag(v, path, uint(len(credentialTypes)))
	f := c.fields(v, path, idx, 1)
	if f == nil {
		return Credential{}
	}
	return Credential{Type: credentialTypes[idx], Hash: c.hex(f[0], path+".hash", 28)}
}

func (c *codec) credentialData(cr Credential, path string) p.Data {
	idx := slices.Index(credentialTypes[:], cr.Type)
	if idx < 0 {
		c.fail(path, fmt.Errorf("unknown credential %s", cr.Type))
		return nil
	}
	return p.Constr(uint(idx), c.bytes(cr.Hash, path+".hash", 28))
}

// ClaimDatum is the nine-field Module-1 datum. Text fields contain UTF-8 bytes as hex.
type ClaimDatum struct {
	ClaimerDID                                string
	ClaimerCredential                         Credential
	ClaimHash, ClaimType, StorageURI          string
	StakeAmount, SubmittedAt, ChallengeWindow int64
	State                                     string
}

// ChallengeDatum is the eleven-field Module-1 datum. The claim token is last.
type ChallengeDatum struct {
	ClaimRef, AuditorDID             string
	AuditorCredential                Credential
	StakeAmount                      int64
	EvidenceHash, EvidenceURI        string
	ChallengedAt, ResolutionDeadline int64
	EligibleJurors                   []string
	State                            ChallengeState
	ClaimToken                       string
}

type ChallengeState struct {
	Type           string
	SelectedJurors []string
	Verdict        Vote
	RefundTo       string
	// The wire data is needed only for a pointer address, which has no Bech32
	// form in the tool result.
	refundPointer p.Data
}

var claimStates = [...]string{"Open", "Challenged", "Validated", "Invalidated"}
var challengeStates = [...]string{"PendingOracle", "PendingJury", "Voting", "Resolved"}

func decodeClaimDatum(raw []byte) (ClaimDatum, error) {
	v, err := decodeData(raw)
	if err != nil {
		return ClaimDatum{}, fmt.Errorf("decodeClaimDatum: %w", err)
	}
	var c codec
	f := c.fields(v, "claim", 0, 9)
	if f == nil {
		return ClaimDatum{}, fmt.Errorf("decodeClaimDatum: %w", c.err)
	}
	cl := ClaimDatum{
		ClaimerDID: c.hex(f[0], "claim.claimer_did", 32), ClaimerCredential: c.credential(f[1], "claim.claimer_credential"),
		ClaimHash: c.hex(f[2], "claim.claim_hash", -1), ClaimType: c.hex(f[3], "claim.claim_type", -1), StorageURI: c.hex(f[4], "claim.storage_uri", -1),
		StakeAmount: c.integer(f[5], "claim.stake_amount", false), SubmittedAt: c.integer(f[6], "claim.submitted_at", true),
		ChallengeWindow: c.integer(f[7], "claim.challenge_window", true),
	}
	idx := c.tag(f[8], "claim.state", uint(len(claimStates)))
	c.fields(f[8], "claim.state", idx, 0)
	if c.err != nil {
		return ClaimDatum{}, fmt.Errorf("decodeClaimDatum: %w", c.err)
	}
	cl.State = claimStates[idx]
	return cl, nil
}

func encodeClaimDatum(cl ClaimDatum) ([]byte, error) {
	var c codec
	idx := slices.Index(claimStates[:], cl.State)
	if idx < 0 {
		return nil, fmt.Errorf("encodeClaimDatum: claim.state: unknown state %s", cl.State)
	}
	return c.encode(p.Constr(0, c.bytes(cl.ClaimerDID, "claim.claimer_did", 32), c.credentialData(cl.ClaimerCredential, "claim.claimer_credential"),
		c.bytes(cl.ClaimHash, "claim.claim_hash", -1), c.bytes(cl.ClaimType, "claim.claim_type", -1), c.bytes(cl.StorageURI, "claim.storage_uri", -1),
		p.Int(cl.StakeAmount), p.Int(cl.SubmittedAt), p.Int(cl.ChallengeWindow), p.Constr(uint(idx))))
}

func decodeChallengeDatum(raw []byte) (ChallengeDatum, error) {
	v, err := decodeData(raw)
	if err != nil {
		return ChallengeDatum{}, fmt.Errorf("decodeChallengeDatum: %w", err)
	}
	var c codec
	f := c.fields(v, "challenge", 0, 11)
	if f == nil {
		return ChallengeDatum{}, fmt.Errorf("decodeChallengeDatum: %w", c.err)
	}
	ch := ChallengeDatum{
		ClaimRef: c.ref(f[0], "challenge.claim_ref"), AuditorDID: c.hex(f[1], "challenge.auditor_did", 32),
		AuditorCredential: c.credential(f[2], "challenge.auditor_credential"), StakeAmount: c.integer(f[3], "challenge.stake_amount", false),
		EvidenceHash: c.hex(f[4], "challenge.evidence_hash", -1), EvidenceURI: c.hex(f[5], "challenge.evidence_uri", -1),
		ChallengedAt: c.integer(f[6], "challenge.challenged_at", true), ResolutionDeadline: c.integer(f[7], "challenge.resolution_deadline", true),
		EligibleJurors: c.hexList(f[8], "challenge.eligible_jurors"), State: c.challengeState(f[9]), ClaimToken: c.hex(f[10], "challenge.claim_token", -1),
	}
	if c.err != nil {
		return ChallengeDatum{}, fmt.Errorf("decodeChallengeDatum: %w", c.err)
	}
	return ch, nil
}

func encodeChallengeDatum(ch ChallengeDatum) ([]byte, error) {
	var c codec
	return c.encode(p.Constr(0, c.refData(ch.ClaimRef, "challenge.claim_ref"), c.bytes(ch.AuditorDID, "challenge.auditor_did", 32),
		c.credentialData(ch.AuditorCredential, "challenge.auditor_credential"), p.Int(ch.StakeAmount), c.bytes(ch.EvidenceHash, "challenge.evidence_hash", -1),
		c.bytes(ch.EvidenceURI, "challenge.evidence_uri", -1), p.Int(ch.ChallengedAt), p.Int(ch.ResolutionDeadline),
		c.hexListData(ch.EligibleJurors, "challenge.eligible_jurors"), c.challengeStateData(ch.State), c.bytes(ch.ClaimToken, "challenge.claim_token", -1)))
}

func (c *codec) hexList(v p.Data, path string) []string {
	items := c.items(v, path)
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = c.hex(item, fmt.Sprintf("%s[%d]", path, i), -1)
		if c.err != nil {
			break
		}
	}
	return out
}

func (c *codec) hexListData(items []string, path string) p.Data {
	out := make([]p.Data, len(items))
	for i, item := range items {
		out[i] = c.bytes(item, fmt.Sprintf("%s[%d]", path, i), -1)
		if c.err != nil {
			break
		}
	}
	return p.List(out...)
}

func (c *codec) challengeState(v p.Data) ChallengeState {
	const path = "challenge.state"
	idx := c.tag(v, path, uint(len(challengeStates)))
	st := ChallengeState{Type: challengeStates[idx]}
	switch idx {
	case 0, 1:
		c.fields(v, path, idx, 0)
	case 2:
		if f := c.fields(v, path, idx, 1); f != nil {
			st.SelectedJurors = c.hexList(f[0], path+".selected_jurors")
		}
	case 3:
		if f := c.fields(v, path, idx, 2); f != nil {
			st.Verdict = c.vote(f[0], path+".verdict")
			if addr := c.address(f[1], path+".refund_to"); c.err == nil {
				if rendered, err := p.Bech32(addr); err == nil {
					st.RefundTo = rendered
				} else {
					st.refundPointer = addr
				}
			}
		}
	}
	return st
}

func (c *codec) challengeStateData(st ChallengeState) p.Data {
	const path = "challenge.state"
	switch st.Type {
	case "PendingOracle":
		return p.Constr(0)
	case "PendingJury":
		return p.Constr(1)
	case "Voting":
		return p.Constr(2, c.hexListData(st.SelectedJurors, path+".selected_jurors"))
	case "Resolved":
		addr := st.refundPointer
		if addr == nil {
			var err error
			addr, err = p.Address(st.RefundTo)
			c.fail(path+".refund_to", err)
		}
		return p.Constr(3, c.voteData(st.Verdict, path+".verdict"), addr)
	default:
		c.fail(path, fmt.Errorf("unknown state %s", st.Type))
		return nil
	}
}
