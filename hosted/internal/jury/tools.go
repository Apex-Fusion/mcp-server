package jury

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const (
	feeTip    = "The wallet needs about 1 AP3X for the fee and one pure AP3X output of at least 5 AP3X as collateral"
	configTip = "The server reads the deployments from " + module1ManifestEnv + " and " + juryManifestsEnv + " (file paths or https URLs of the manifests)"
	juryTip   = "vector_get_jury lists the jurors with their token names, bonds and exit state; vector_get_jury_cases lists the cases"
)

type juryArgs struct {
	Change       string       `json:"changeAddress"`
	Jury         *string      `json:"jury"`
	Agent        string       `json:"agent"`
	Juror        string       `json:"juror"`
	Case         string       `json:"case"`
	Claim        string       `json:"claim"`
	Challenge    string       `json:"challenge"`
	Step         string       `json:"step"`
	Minutes      int          `json:"valid_minutes"`
	Bond         *json.Number `json:"bond"`
	Amount       json.Number  `json:"amount"`
	PromptText   *string      `json:"prompt_text"`
	PromptBase64 *string      `json:"prompt_base64"`
	PromptMedia  string       `json:"prompt_media_type"`
	Vote         Vote         `json:"vote"`
	Salt         *string      `json:"salt"`
	RecordText   *string      `json:"record_text"`
	RecordBase64 *string      `json:"record_base64"`
	RecordHash   string       `json:"record_hash"`
	RecordInline *bool        `json:"record_in_metadata"`
	RecordURI    *string      `json:"record_uri"`
	RecordMedia  string       `json:"record_media_type"`
}

type juryTools struct {
	c          *provider.Client
	d          *deployment.Deployment
	indexerURL string
}

// Register adds the seven jury tools. Module-1 and document tools register
// separately. Only the source list is parsed at startup; a tool loads and
// checks the manifests before relying on their deployments.
func Register(tools map[string]server.Handler, c *provider.Client, d *deployment.Deployment) error {
	if _, err := serverSources(); err != nil {
		return err
	}
	indexerURL := os.Getenv("VECTOR_MARKETPLACE_INDEXER_URL")
	if indexerURL == "" {
		indexerURL = "https://mp-indexer.vector.apexfusion.org"
	}
	s := juryTools{c: c, d: d, indexerURL: strings.TrimRight(indexerURL, "/")}
	register := func(name, failure string, handler func(context.Context, juryArgs) (string, error), tips ...string) {
		tools[name] = func(ctx context.Context, input json.RawMessage) (string, error) {
			var a juryArgs
			if err := json.Unmarshal(input, &a); err != nil {
				return "", err
			}
			var text string
			var err error
			if len(a.Change) > 1024 {
				err = fmt.Errorf("Invalid change address: The text has %d characters, and an address has at most 1024. It starts with: %.40s", len(a.Change), a.Change)
			} else {
				text, err = handler(ctx, a)
			}
			if err != nil {
				action := failure
				if name == "vector_build_jury_exit" && a.Step == "request" {
					action = "build juror exit request"
				}
				return render.Failure(action, err, tips...), nil
			}
			return text, nil
		}
	}
	register("vector_build_jury_register", "build juror registration", s.register,
		"The DID must be Active and a lineage root, and your wallet key must be its controller or a listed key with the transaction purpose (vector_resolve_did shows them)",
		"The wallet needs the bond plus about 2 AP3X, and one pure AP3X output of at least 5 AP3X as collateral", configTip)
	register("vector_build_jury_exit", "build juror exit", s.exit, juryTip, feeTip, configTip)
	register("vector_build_jury_topup", "build juror top-up", s.topup, juryTip, feeTip, configTip)
	register("vector_build_jury_commit", "build juror commit", s.commit,
		"The case must be Open and in its commit window; the juror must be past its eligibility delay, without an exit request, not a party, and without a ballot in the case", juryTip, feeTip, configTip)
	register("vector_build_jury_reveal", "build juror reveal", s.reveal,
		"The vote, the salt and the record must be exactly those of the commit", "The case must be Open and in its reveal window (vector_get_jury_cases shows the windows)", juryTip, feeTip, configTip)
	register("vector_get_jury", "read the jury", s.read, configTip, "The node may be unreachable; retry in a minute")
	register("vector_get_jury_cases", "read the jury cases", s.cases, configTip, "The node or Koios may be unreachable; retry in a minute")
	return nil
}

func (s juryTools) config(ctx context.Context) (*juryConfig, error) {
	sources, err := serverSources()
	if err != nil {
		return nil, err
	}
	if len(sources.Juries) == 0 {
		return nil, errors.New(juryNotConfigured)
	}
	return loadConfig(ctx, s.c, s.d)
}

func (s juryTools) deployment(ctx context.Context, selector *string) (*JuryDeployment, error) {
	cfg, err := s.config(ctx)
	if err != nil {
		return nil, err
	}
	name := ""
	if selector != nil {
		name = *selector
	}
	return juryOf(cfg, name)
}

func (s juryTools) deployments(ctx context.Context, selector *string) ([]JuryDeployment, error) {
	cfg, err := s.config(ctx)
	if err != nil {
		return nil, err
	}
	if selector == nil {
		return cfg.Juries, nil
	}
	j, err := juryOf(cfg, *selector)
	if err != nil {
		return nil, err
	}
	return []JuryDeployment{*j}, nil
}

func testTag(j *JuryDeployment) string {
	if j.Test {
		return " (test deployment)"
	}
	return ""
}

func juryFact(j *JuryDeployment) [2]string {
	return [2]string{"Jury", j.Hash + " at " + j.Address + testTag(j)}
}

func (s juryTools) register(ctx context.Context, a juryArgs) (string, error) {
	j, err := s.deployment(ctx, a.Jury)
	if err != nil {
		return "", err
	}
	juror, err := ledger.Identifier(a.Agent)
	if err != nil {
		return "", err
	}
	prompt, err := documentBytes(a.PromptText, a.PromptBase64, "prompt")
	if err != nil {
		return "", err
	}
	bond := j.Params.BondMin
	if a.Bond != nil {
		bond, err = apexLovelace(*a.Bond)
		if err != nil {
			return "", err
		}
	}
	r, err := buildJuryRegister(ctx, s.c, j, a.Change, juror, prompt, a.PromptMedia, bond, time.Now().UnixMilli(), a.Minutes)
	if err != nil {
		return "", err
	}
	facts := [][2]string{
		juryFact(j),
		{"Juror token", fmt.Sprintf("%s (from the seed %s: if that output is spent first, build again)", r.token, r.seed)},
		{"Juror output", fmt.Sprintf("#%d at %s, bond %s", r.index, j.Address, ada(r.bond))},
		{"Juror", did(juror) + ", owner key " + r.owner},
		{"Prompt hash", r.promptHash + " (the prompt document is in the metadata of this transaction)"},
		{"Can vote from", fmt.Sprintf("%s (registration %s plus the eligibility delay)", render.ISO(r.eligibleAt), render.ISO(r.registeredAt))},
	}
	return r.text("Juror Registration Built", facts, map[string]any{
		"jury": j.Hash, "juror_token": r.token, "juror_output_index": r.index, "agent_did": did(juror), "owner": r.owner, "prompt_hash": r.promptHash,
		"bond_lovelace": units(r.bond), "registered_at": r.registeredAt, "eligible_from": r.eligibleAt, "seed": r.seed,
	}, "")
}

func (r jurorBuild) facts(j *JuryDeployment) [][2]string {
	return [][2]string{juryFact(j), {"Juror", fmt.Sprintf("%s of %s, owner key %s", r.juror.token, did(r.juror.datum.Agent), r.juror.datum.Owner)}}
}

func (r jurorBuild) json(j *JuryDeployment) map[string]any {
	return map[string]any{
		"jury": j.Hash, "juror_token": r.juror.token, "agent_did": did(r.juror.datum.Agent), "owner": r.juror.datum.Owner,
		"juror_output_index": r.index, "juror_lovelace": units(r.lovelace), "exit_after": r.juror.datum.ExitAfter, "open_votes": len(r.juror.datum.Open),
	}
}

func (s juryTools) exit(ctx context.Context, a juryArgs) (string, error) {
	j, err := s.deployment(ctx, a.Jury)
	if err != nil {
		return "", err
	}
	action := uint(jurorExit)
	if a.Step == "request" {
		action = jurorRequestExit
	}
	r, err := buildJurorAction(ctx, s.c, j, a.Change, a.Juror, action, 0, time.Now().UnixMilli(), a.Minutes)
	if err != nil {
		return "", err
	}
	facts := r.facts(j)
	if action == jurorRequestExit {
		facts = append(facts, [2]string{"Exit possible from", fmt.Sprintf("%s (the end of the window plus the exit notice), when no vote is open", render.ISO(*r.juror.datum.ExitAfter))},
			[2]string{"Juror output", fmt.Sprintf("#%d, %s (unchanged)", *r.index, ada(r.lovelace))})
		return r.text("Juror Exit Request Built", facts, r.json(j), "After the request the juror cannot commit. Reveal every open vote in its reveal window: an unrevealed vote costs 25 AP3X.")
	}
	facts = append(facts, [2]string{"Returned to the wallet", ada(r.lovelace) + " (the juror token is burned)"})
	return r.text("Juror Exit Built", facts, r.json(j), "")
}

func (s juryTools) topup(ctx context.Context, a juryArgs) (string, error) {
	j, err := s.deployment(ctx, a.Jury)
	if err != nil {
		return "", err
	}
	amount, err := apexLovelace(a.Amount)
	if err != nil {
		return "", err
	}
	r, err := buildJurorAction(ctx, s.c, j, a.Change, a.Juror, jurorTopUp, amount, time.Now().UnixMilli(), a.Minutes)
	if err != nil {
		return "", err
	}
	facts := append(r.facts(j), [2]string{"Juror output", fmt.Sprintf("#%d, %s after the top-up", *r.index, ada(r.lovelace))})
	return r.text("Juror Top-up Built", facts, r.json(j), "")
}

func (r voteBuild) facts(j *JuryDeployment) [][2]string {
	k := r.kase
	output := fmt.Sprintf("#%d, %s", r.caseIndex, ada(r.caseLovelace))
	if r.caseLovelace > r.caseBefore {
		output += fmt.Sprintf(" (%s added for the ledger minimum of the larger case datum)", ada(r.caseLovelace-r.caseBefore))
	}
	return [][2]string{
		juryFact(j), {"Juror", r.jurorToken + " of " + did(r.agent)},
		{"Case", fmt.Sprintf("%s (challenge %s), claimer %s, auditor %s", r.caseToken, k.Challenge, did(k.Claimer), did(k.Auditor))},
		{"Case output", output},
	}
}

func (r voteBuild) json(j *JuryDeployment, vote Vote) map[string]any {
	return map[string]any{
		"jury": j.Hash, "juror_token": r.jurorToken, "case_token": r.caseToken, "challenge": r.kase.Challenge, "agent_did": did(r.agent),
		"vote": vote, "record_hash": r.recordHash, "commit": r.commit, "reveal_end": r.kase.RevealEnd, "juror_output_index": r.jurorIndex,
		"case_output_index": r.caseIndex, "case_lovelace": units(r.caseLovelace),
	}
}

func (s juryTools) commit(ctx context.Context, a juryArgs) (string, error) {
	recordHash := strings.ToLower(a.RecordHash)
	if a.RecordText != nil || a.RecordBase64 != nil {
		raw, err := documentBytes(a.RecordText, a.RecordBase64, "record")
		if err != nil {
			return "", err
		}
		if len(raw) > maxDocumentBytes {
			return "", fmt.Errorf("The record has %d bytes; one transaction carries at most %d, so it could not be revealed.", len(raw), maxDocumentBytes)
		}
		actual := documentHash(raw)
		if recordHash != "" && recordHash != actual {
			return "", fmt.Errorf("record_hash %s is not the hash of the record (%s).", recordHash, actual)
		}
		recordHash = actual
	} else if recordHash == "" {
		return "", errors.New("Give the juror record (record_text or record_base64) or its hash (record_hash).")
	}
	generated := a.Salt == nil
	var salt string
	if generated {
		var b [32]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		salt = hex.EncodeToString(b[:])
	} else {
		salt = strings.ToLower(*a.Salt)
	}
	j, err := s.deployment(ctx, a.Jury)
	if err != nil {
		return "", err
	}
	r, err := buildJuryCommit(ctx, s.c, j, voteParams{change: a.Change, juror: a.Juror, kase: a.Case, vote: a.Vote, salt: salt,
		recordHash: recordHash, now: time.Now().UnixMilli(), minutes: a.Minutes})
	if err != nil {
		return "", err
	}
	opens, ends := render.ISO(r.kase.CommitEnd), render.ISO(r.kase.RevealEnd)
	saltText := salt
	if generated {
		saltText += " (NEW: made by this tool)"
	}
	facts := append(r.facts(j), [2]string{"Vote", string(a.Vote) + " (secret until the reveal)"},
		[2]string{"Record hash", r.recordHash}, [2]string{"Salt", saltText}, [2]string{"Commitment", r.commit}, [2]string{"Reveal window", opens + " to " + ends})
	extra := r.json(j, a.Vote)
	extra["salt"], extra["salt_generated"], extra["commit_end"] = salt, generated, r.kase.CommitEnd
	note := fmt.Sprintf("KEEP THE SALT %s AND THE EXACT RECORD BYTES. The reveal (vector_build_jury_reveal) needs the vote, the salt and the record, from %s to %s. Without them the juror cannot reveal and loses 25 AP3X of its bond.", salt, opens, ends)
	return r.text("Juror Commit Built", facts, extra, note)
}

func (s juryTools) reveal(ctx context.Context, a juryArgs) (string, error) {
	withRecord := a.RecordInline == nil || *a.RecordInline
	var raw []byte
	if withRecord || a.RecordText != nil || a.RecordBase64 != nil {
		var err error
		raw, err = documentBytes(a.RecordText, a.RecordBase64, "record")
		if err != nil {
			return "", err
		}
	}
	preparation, err := prepareReveal(raw, a.RecordHash, a.RecordMedia, withRecord, a.RecordURI)
	if err != nil {
		return "", err
	}
	if a.Salt == nil {
		return "", errors.New("Give the 32-byte salt of the commit.")
	}
	j, err := s.deployment(ctx, a.Jury)
	if err != nil {
		return "", err
	}
	r, err := buildJuryReveal(ctx, s.c, j, voteParams{change: a.Change, juror: a.Juror, kase: a.Case, vote: a.Vote, salt: strings.ToLower(*a.Salt),
		now: time.Now().UnixMilli(), minutes: a.Minutes}, preparation, withRecord)
	if err != nil {
		return "", err
	}
	ends := render.ISO(r.kase.RevealEnd)
	var recordText, note string
	if withRecord {
		recordText = fmt.Sprintf("%d bytes, hash %s, in the metadata of this transaction", len(raw), r.recordHash)
		note = fmt.Sprintf("Submit before %s, the end of the reveal window.", ends)
	} else {
		recordText = fmt.Sprintf("hash %s, in the transaction of %s (overflow; this reveal carries the reference)", r.recordHash, *a.RecordURI)
		note = fmt.Sprintf("Submit before %s. This reveal carries no record, only the reference %s: the record (hash %s) must be on chain in a juror-record document published in the reveal window (Module-1 jury specification, Section 10.4).", ends, *a.RecordURI, r.recordHash)
	}
	t := r.kase.Tally
	facts := append(r.facts(j), [2]string{"Vote", fmt.Sprintf("%s (the commitment %s matches)", a.Vote, r.commit)},
		[2]string{"Record", recordText}, [2]string{"Tally after the reveal", fmt.Sprintf("ClaimerWins %d, AuditorWins %d, Inconclusive %d", t.Claimer, t.Auditor, t.Inconclusive)})
	extra := r.json(j, a.Vote)
	extra["record_in_metadata"], extra["tally"] = withRecord, t
	return r.text("Juror Reveal Built", facts, extra, note)
}

func (s juryTools) read(ctx context.Context, a juryArgs) (string, error) {
	agent, err := filterAgent(a.Agent)
	if err != nil {
		return "", err
	}
	juries, err := s.deployments(ctx, a.Jury)
	if err != nil {
		return "", err
	}
	return readJuryText(ctx, s.c, juries, agent, time.Now().UnixMilli())
}

func (s juryTools) cases(ctx context.Context, a juryArgs) (string, error) {
	agent, err := filterAgent(a.Agent)
	if err != nil {
		return "", err
	}
	juries, err := s.deployments(ctx, a.Jury)
	if err != nil {
		return "", err
	}
	return readCasesText(ctx, s.c, juries, s.indexerURL, caseFilter{claim: strings.ToLower(a.Claim), challenge: strings.ToLower(a.Challenge), agent: agent}, time.Now().UnixMilli())
}

func filterAgent(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	return ledger.Identifier(raw)
}
