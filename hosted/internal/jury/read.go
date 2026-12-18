package jury

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

var tokenPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

type jurorOutput struct {
	token string
	u     common.Utxo
	datum JurorDatum
}

type caseOutput struct {
	token string
	u     common.Utxo
	datum CaseDatum
}

type juryOutputs struct {
	jurors []jurorOutput
	cases  []caseOutput
	other  int
}

func readJuryOutputs(ctx context.Context, c *provider.Client, jury *JuryDeployment) (juryOutputs, error) {
	var out juryOutputs
	var policy common.Blake2b224
	if err := policy.UnmarshalText([]byte(jury.Hash)); err != nil {
		return out, err
	}
	rows, err := c.UTxOs(ctx, jury.Address)
	if err != nil {
		return out, err
	}
	for _, u := range rows {
		if acceptJuryOutput(u, jury.Address, policy, &out) {
			continue
		}
		out.other++
	}
	return out, nil
}

func acceptJuryOutput(u common.Utxo, address string, policy common.Blake2b224, out *juryOutputs) bool {
	o := u.Output
	assets, inline := o.Assets(), o.Datum()
	if assets == nil || inline == nil || o.ScriptRef() != nil || o.Address().String() != address || len(assets.Policies()) != 1 {
		return false
	}
	token := policyToken(u, policy)
	if len(token) != 64 {
		return false
	}
	var c codec
	switch token[:8] {
	case jurorPrefix:
		v := decodeJuror(&c, inline.Data)
		if c.err == nil {
			out.jurors = append(out.jurors, jurorOutput{token: token, u: u, datum: *v})
			return true
		}
	case casePrefix:
		v := decodeCase(&c, inline.Data)
		if c.err == nil {
			out.cases = append(out.cases, caseOutput{token: token, u: u, datum: *v})
			return true
		}
	}
	return false
}

func pickJuror(outputs juryOutputs, selector string, jury *JuryDeployment) (*jurorOutput, error) {
	v := strings.ToLower(strings.TrimSpace(selector))
	for i := range outputs.jurors {
		if outputs.jurors[i].token == v {
			return &outputs.jurors[i], nil
		}
	}
	if ref := canonicalRef(v); ref != "" {
		for i := range outputs.jurors {
			if ledger.Ref(outputs.jurors[i].u) == ref {
				return &outputs.jurors[i], nil
			}
		}
		return nil, fmt.Errorf("%s is not a live juror output of the jury %s: it was spent (every juror action moves the output) or it is not a juror. Name the juror by its token name.", ref, jury.Hash)
	}
	if strings.HasPrefix(v, jurorPrefix) && tokenPattern.MatchString(v) {
		return nil, fmt.Errorf("No live juror of the jury %s holds the juror token %s: the juror exited, or the name is wrong.", jury.Hash, v)
	}
	agent, err := ledger.Identifier(selector)
	if err != nil {
		return nil, fmt.Errorf("%.120q names no juror: give the juror token name (jrr_…, 64 hex), the juror output reference or the juror DID.", selector)
	}
	var found *jurorOutput
	var tokens []string
	for i := range outputs.jurors {
		j := &outputs.jurors[i]
		if j.datum.Agent != agent {
			continue
		}
		if found == nil {
			found = j
			continue
		}
		if tokens == nil {
			tokens = []string{found.token}
		}
		tokens = append(tokens, j.token)
	}
	if len(tokens) > 0 {
		return nil, fmt.Errorf("%s has %d juror outputs (%s): name one by its token name.", did(agent), len(tokens), strings.Join(tokens, ", "))
	}
	if found == nil {
		return nil, fmt.Errorf("%s has no juror output in the jury %s: register it with vector_build_jury_register.", did(agent), jury.Hash)
	}
	return found, nil
}

func pickCase(outputs juryOutputs, selector string, jury *JuryDeployment) (*caseOutput, error) {
	v := strings.ToLower(strings.TrimSpace(selector))
	for i := range outputs.cases {
		if outputs.cases[i].token == v {
			return &outputs.cases[i], nil
		}
	}
	if ref := canonicalRef(v); ref != "" {
		for i := range outputs.cases {
			if ledger.Ref(outputs.cases[i].u) == ref {
				return &outputs.cases[i], nil
			}
		}
		return nil, fmt.Errorf("%s is not a live case output of the jury %s: every commit and reveal moves the case output. Name the case by its token name.", ref, jury.Hash)
	}
	if !tokenPattern.MatchString(v) {
		return nil, fmt.Errorf("%.120q names no case: give the case token name (cas_…, 64 hex), the case output reference, or the token name of its claim (clm_…) or challenge (chl_…).", selector)
	}
	var found *caseOutput
	var tokens []string
	for i := range outputs.cases {
		c := &outputs.cases[i]
		if c.datum.Claim != v && c.datum.Challenge != v {
			continue
		}
		if found == nil {
			found = c
			continue
		}
		if tokens == nil {
			tokens = []string{found.token}
		}
		tokens = append(tokens, c.token)
	}
	if len(tokens) > 0 {
		return nil, fmt.Errorf("%s has %d live cases (%s): name one by its token name; vector_get_jury_cases shows which one is canonical.", v, len(tokens), strings.Join(tokens, ", "))
	}
	if found == nil {
		return nil, fmt.Errorf("The jury %s has no live case %s: the case closed, it is in another deployment, or the name is wrong (vector_get_jury_cases lists the cases).", jury.Hash, v)
	}
	return found, nil
}

func jurorStanding(j jurorOutput, p JuryParams, now int64) (eligible int64, blockers []string, exit string) {
	eligible = j.datum.RegisteredAt + p.EligibilityDelay
	blockers = []string{}
	if now < eligible {
		blockers = append(blockers, "it can vote from "+render.ISO(eligible))
	}
	if j.datum.ExitAfter != nil {
		blockers = append(blockers, "it asked to exit")
	}
	if j.u.Output.Amount().Int64() < p.BondMin {
		blockers = append(blockers, "its bond is below bond_min")
	}
	exit = "none"
	if j.datum.ExitAfter != nil {
		exit = "requested"
		if now >= *j.datum.ExitAfter && len(j.datum.Open) == 0 {
			exit = "possible"
		}
	}
	return eligible, blockers, exit
}

func casePhase(c CaseDatum, now int64) string {
	switch {
	case c.State == "Settling":
		return "settling"
	case now < c.CommitEnd:
		return "commit"
	case now < c.RevealEnd:
		return "reveal"
	default:
		return "finalize"
	}
}

type liveCase struct {
	jury *JuryDeployment
	c    caseOutput
}

func caseDocumentURIs(ctx context.Context, c *provider.Client, shown []liveCase) (map[string]string, error) {
	refs := make([]string, 0, 2*len(shown))
	seen := make(map[string]bool, cap(refs))
	for _, item := range shown {
		for _, ref := range [...]string{item.c.datum.ClaimOut, item.c.datum.ChallengeOut} {
			if !seen[ref] {
				seen[ref] = true
				refs = append(refs, ref)
			}
		}
	}
	uris := make(map[string]string, len(refs))
	for batch := range slices.Chunk(refs, 50) {
		var rows []struct {
			Hash   string  `json:"tx_hash"`
			Index  *uint32 `json:"tx_index"`
			Inline *struct {
				Bytes string `json:"bytes"`
			} `json:"inline_datum"`
		}
		if err := c.Koios(ctx, "utxo_info", map[string]any{"_utxo_refs": batch, "_extended": true}, &rows); err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.Index == nil || row.Inline == nil || row.Inline.Bytes == "" {
				continue
			}
			ref := strings.ToLower(row.Hash) + "#" + strconv.FormatUint(uint64(*row.Index), 10)
			if !seen[ref] {
				continue
			}
			raw, err := hex.DecodeString(row.Inline.Bytes)
			if err != nil {
				continue
			}
			if claim, err := decodeClaimDatum(raw); err == nil {
				uris[ref] = claim.StorageURI
			} else if challenge, err := decodeChallengeDatum(raw); err == nil {
				uris[ref] = challenge.EvidenceURI
			}
		}
	}
	return uris, nil
}

func indexerCanonical(ctx context.Context, indexerURL string) (map[string]bool, error) {
	status, raw, err := outbound.Fetch(ctx, http.MethodGet, indexerURL+"/jury/cases", http.Header{
		"Accept": {"application/json"}, "User-Agent": {"vector-mcp-builder"},
	}, nil, 32<<20, 10*time.Second)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, nil
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("the marketplace indexer answered %d", status)
	}
	return parseCanonical(raw)
}

func parseCanonical(raw []byte) (map[string]bool, error) {
	raw = bytes.TrimSpace(raw)
	if !json.Valid(raw) {
		return nil, errors.New("the marketplace indexer answered /jury/cases without JSON")
	}
	if raw[0] == '{' {
		var body struct {
			Cases json.RawMessage `json:"cases"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, errors.New("the marketplace indexer answered /jury/cases without a list of cases")
		}
		raw = bytes.TrimSpace(body.Cases)
	}
	if len(raw) == 0 || raw[0] != '[' {
		return nil, errors.New("the marketplace indexer answered /jury/cases without a list of cases")
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, errors.New("the marketplace indexer answered /jury/cases without a list of cases")
	}
	flags := make(map[string]bool, len(rows))
	for _, row := range rows {
		var r struct {
			Case      *string `json:"case"`
			Canonical *bool   `json:"canonical"`
		}
		if json.Unmarshal(row, &r) == nil && r.Case != nil && r.Canonical != nil {
			flags[strings.ToLower(*r.Case)] = *r.Canonical
		}
	}
	return flags, nil
}

func hours(ms int64) string {
	return strconv.FormatFloat(math.Round(float64(ms)/36_000)/100, 'f', -1, 64) + " h"
}

func paramsJSON(j JuryParams) map[string]any {
	var treasury any
	if addr, err := p.Bech32(j.Treasury); err == nil {
		treasury = addr
	}
	v := map[string]any{"identity_hash": j.IdentityHash, "m1_claim": j.M1Claim, "m1_challenge": j.M1Challenge, "treasury": treasury}
	for i, n := range j.numbers() {
		if i < 3 {
			v[juryParamFields[4+i]] = units(n)
		} else {
			v[juryParamFields[4+i]] = n
		}
	}
	return v
}

func readJuryText(ctx context.Context, c *provider.Client, juries []JuryDeployment, agent string, now int64) (string, error) {
	var md strings.Builder
	md.WriteString("# Module-1 Jury\n\n")
	result := make([]map[string]any, 0, len(juries))
	for i := range juries {
		j := &juries[i]
		out, err := readJuryOutputs(ctx, c, j)
		if err != nil {
			return "", err
		}
		if i > 0 {
			md.WriteString("\n\n")
		}
		p := j.Params
		fmt.Fprintf(&md, "## Jury %s%s\n\n**Address:** %s\n**Reference script:** %s\n**Manifest:** %s", j.Hash, testTag(j), j.Address, j.Ref, render.Cell(j.Source, 300))
		if j.Time != nil && *j.Time != "" {
			fmt.Fprintf(&md, " (deployed %s)", render.Cell(*j.Time, 40))
		}
		fmt.Fprintf(&md, "\n**Bond:** at least %s; slash %s per unrevealed vote; floor %s\n", ada(p.BondMin), ada(p.Slash), ada(p.JurorFloor))
		fmt.Fprintf(&md, "**Times:** eligibility %s, exit notice %s, commit %s, reveal %s, margin %s, fee claims %s\n",
			hours(p.EligibilityDelay), hours(p.ExitNotice), hours(p.CommitWindow), hours(p.RevealWindow), hours(p.ResolveMargin), hours(p.ClaimPeriod))
		fmt.Fprintf(&md, "**Result rule:** at least %d revealed votes and %d/%d of them for one side\n**Outputs:** %d jurors, %d live cases",
			p.Quorum, p.MajorityNum, p.MajorityDen, len(out.jurors), len(out.cases))
		if out.other > 0 {
			fmt.Fprintf(&md, ", %d other outputs (not jury outputs)", out.other)
		}
		md.WriteString("\n\n")
		jurors := make([]map[string]any, 0, len(out.jurors))
		for _, u := range out.jurors {
			v := u.datum
			if agent != "" && v.Agent != agent {
				continue
			}
			if len(jurors) == 0 {
				md.WriteString("| juror token | DID | bond | can vote now | exit | open votes |\n|---|---|---|---|---|---|")
			}
			eligible, blockers, exit := jurorStanding(u, p, now)
			voteText, exitText := "yes", "-"
			if len(blockers) != 0 {
				voteText = render.Cell(strings.Join(blockers, "; "), 200)
			}
			if v.ExitAfter != nil {
				exitText = fmt.Sprintf("%s (from %s)", exit, render.ISO(*v.ExitAfter))
			}
			bond := u.u.Output.Amount().Int64()
			fmt.Fprintf(&md, "\n| `%s` | %s | %s | %s | %s | %d |", u.token, did(v.Agent), ada(bond), voteText, exitText, len(v.Open))
			jurors = append(jurors, map[string]any{
				"juror_token": u.token, "utxo": ledger.Ref(u.u), "agent_did": did(v.Agent), "owner": v.Owner, "prompt_hash": v.PromptHash,
				"bond_lovelace": units(bond), "registered_at": v.RegisteredAt, "eligible_from": eligible, "can_vote_now": len(blockers) == 0,
				"blockers": blockers, "exit_after": v.ExitAfter, "exit": exit, "open": v.Open,
			})
		}
		if len(jurors) == 0 {
			if agent == "" {
				md.WriteString("No jurors.")
			} else {
				fmt.Fprintf(&md, "No juror output of %s.", did(agent))
			}
		}
		result = append(result, map[string]any{
			"jury": j.Hash, "address": j.Address, "reference_script": j.Ref, "network": j.Network, "test": j.Test, "manifest": j.Source,
			"time": j.Time, "params": paramsJSON(p), "live_cases": len(out.cases), "other_outputs": out.other, "jurors": jurors,
		})
	}
	md.WriteString("\n\nThe commit also checks the juror's identity record: Active, a lineage root, and the owner key declared.")
	return render.WithJSON(md.String(), result)
}

type caseFilter struct{ claim, challenge, agent string }

func (f caseFilter) matches(c CaseDatum) bool {
	if f.claim != "" && c.Claim != f.claim || f.challenge != "" && c.Challenge != f.challenge {
		return false
	}
	return f.agent == "" || c.Claimer == f.agent || c.Auditor == f.agent || slices.ContainsFunc(c.Ballots, func(b ballot) bool { return b.Agent == f.agent })
}

func readCasesText(ctx context.Context, c *provider.Client, juries []JuryDeployment, indexerURL string, f caseFilter, now int64) (string, error) {
	var shown []liveCase
	for i := range juries {
		j := &juries[i]
		out, err := readJuryOutputs(ctx, c, j)
		if err != nil {
			return "", err
		}
		for _, row := range out.cases {
			if f.matches(row.datum) {
				shown = append(shown, liveCase{jury: j, c: row})
			}
		}
	}
	var notes caseNotes
	if len(shown) > 0 {
		flags, err := indexerCanonical(ctx, indexerURL)
		notes.flags = flags
		if err != nil {
			notes.flagsWhy = "the marketplace indexer could not be read: " + err.Error()
		} else if flags == nil {
			notes.flagsWhy = "the marketplace indexer has no /jury/cases route yet"
		}
		notes.uris, err = caseDocumentURIs(ctx, c, shown)
		if err != nil {
			notes.urisWhy = "Koios could not be read: " + err.Error()
		}
	}
	return formatCases(shown, f, notes, now)
}

type caseNotes struct {
	flags             map[string]bool
	uris              map[string]string
	flagsWhy, urisWhy string
}

func (n caseNotes) canonical(token string) (any, any, string) {
	if v, ok := n.flags[token]; ok {
		if v {
			return true, nil, "yes"
		}
		return false, nil, "no (the relay resolves the dispute with another case)"
	}
	why := n.flagsWhy
	if n.flags != nil {
		why = "the marketplace indexer does not know this case yet"
	}
	return nil, why, "unknown (" + render.Cell(why, 300) + ")"
}

func (n caseNotes) uri(ref string) (any, string) {
	if h, ok := n.uris[ref]; ok {
		b, err := hex.DecodeString(h)
		v := "0x" + h
		if err == nil && utf8.Valid(b) {
			v = string(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")))
		}
		return v, render.Cell(v, 300)
	}
	if n.urisWhy != "" {
		return nil, "unknown (" + render.Cell(n.urisWhy, 200) + ")"
	}
	return nil, "unknown"
}

func formatCases(shown []liveCase, f caseFilter, notes caseNotes, now int64) (string, error) {
	var md strings.Builder
	result := make([]map[string]any, 0, len(shown))
	if len(shown) == 0 {
		md.WriteString("# Module-1 Jury Cases\n\nNo live case")
		if f.claim != "" {
			md.WriteString(" of the claim " + f.claim)
		}
		if f.challenge != "" {
			md.WriteString(" of the challenge " + f.challenge)
		}
		if f.agent != "" {
			md.WriteString(" with " + did(f.agent))
		}
		md.WriteString(". A case closes when it is finalized without fee shares, or when it is closed after the fee claims.")
	} else {
		fmt.Fprintf(&md, "# Module-1 Jury Cases (%d)", len(shown))
		for _, v := range shown {
			result = append(result, formatCase(&md, v, notes, now))
		}
	}
	return render.WithJSON(md.String(), result)
}

func formatCase(md *strings.Builder, v liveCase, notes caseNotes, now int64) map[string]any {
	c := v.c.datum
	flag, flagWhy, canonicalText := notes.canonical(v.c.token)
	claimURI, claimText := notes.uri(c.ClaimOut)
	evidenceURI, evidenceText := notes.uri(c.ChallengeOut)
	phase, result := casePhase(c, now), outcome(c.Tally, v.jury.Params)
	utxo, lovelace := ledger.Ref(v.c.u), v.c.u.Output.Amount().Int64()
	refundText := "a pointer address"
	var refund any
	if address, err := p.Bech32(c.RefundTo); err == nil {
		refund, refundText = address, address
	}
	fmt.Fprintf(md, "\n\n## Case %s (cas_…)\n\n**Jury:** %s\n**Case output:** %s, %s\n**Canonical:** %s\n", v.c.token, v.jury.Hash, utxo, ada(lovelace), canonicalText)
	fmt.Fprintf(md, "**Claim:** %s (output %s)\n**Challenge:** %s (output %s)\n**Claimer:** %s\n**Auditor:** %s\n", c.Claim, c.ClaimOut, c.Challenge, c.ChallengeOut, did(c.Claimer), did(c.Auditor))
	fmt.Fprintf(md, "**Claim document:** %s (hash %s)\n**Evidence document:** %s (hash %s)\n", claimText, c.ClaimHash, evidenceText, c.EvidenceHash)
	fmt.Fprintf(md, "**Windows:** opened %s, commit until %s, reveal until %s; challenge deadline %s\n**Phase now:** %s",
		render.ISO(c.OpenedAt), render.ISO(c.CommitEnd), render.ISO(c.RevealEnd), render.ISO(c.Deadline), phase)
	var share any
	if c.State == "Settling" {
		share = units(c.Share)
		fmt.Fprintf(md, " (share %s per revealed vote)", ada(c.Share))
	}
	fmt.Fprintf(md, "\n**Fee:** %s; refund to %s\n**Tally:** ClaimerWins %d, AuditorWins %d, Inconclusive %d (%d revealed); result of the tally now: %s\n\n",
		ada(c.Fee), render.Cell(refundText, 120), c.Tally.Claimer, c.Tally.Auditor, c.Tally.Inconclusive, c.Tally.revealed(), result)
	ballots := make([]map[string]any, 0, len(c.Ballots))
	if len(c.Ballots) == 0 {
		md.WriteString("No ballots.")
	} else {
		md.WriteString("| juror token | DID | status |\n|---|---|---|")
	}
	for _, b := range c.Ballots {
		status := b.Status
		var vote any
		if b.Status != "Committed" {
			vote, status = b.Vote, status+" "+string(b.Vote)
		}
		fmt.Fprintf(md, "\n| `%s` | %s | %s |", b.Juror, did(b.Agent), status)
		ballots = append(ballots, map[string]any{"juror_token": b.Juror, "agent_did": did(b.Agent), "commit": b.Commit, "status": b.Status, "vote": vote})
	}
	return map[string]any{
		"jury": v.jury.Hash, "case_token": v.c.token, "utxo": utxo, "lovelace": units(lovelace), "canonical": flag, "canonical_note": flagWhy,
		"claim": c.Claim, "challenge": c.Challenge, "claim_out": c.ClaimOut, "challenge_out": c.ChallengeOut, "claimer_did": did(c.Claimer), "auditor_did": did(c.Auditor),
		"claim_hash": c.ClaimHash, "claim_uri": claimURI, "evidence_hash": c.EvidenceHash, "evidence_uri": evidenceURI,
		"deadline": c.Deadline, "opened_at": c.OpenedAt, "commit_end": c.CommitEnd, "reveal_end": c.RevealEnd, "phase": phase,
		"state": c.State, "share": share, "fee": units(c.Fee), "refund_to": refund, "ballots": ballots, "tally": c.Tally, "revealed": c.Tally.revealed(), "outcome": result,
	}
}
