package jury

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Salvionied/apollo/v2"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/babbage"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
	"github.com/blinklabs-io/plutigo/syn"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

type juryVectors struct {
	Params     string `json:"params_cbor"`
	CaseToken  string `json:"case_token"`
	JurorToken string `json:"juror_token"`
	CaseDatum  string `json:"case_datum"`
	JurorDatum string `json:"juror_datum"`
	Agent      string `json:"agent"`
	Salt       string `json:"salt"`
	RecordHash string `json:"record_hash"`
	Record     string `json:"record_preimage_text"`
	Commit     string `json:"commit"`
	Reveal     string `json:"spend_case_reveal"`
	Register   string `json:"mint_register"`
}

func juryHex(t *testing.T, v string) []byte {
	t.Helper()
	b, err := hex.DecodeString(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestJuryCodecReferenceVectors(t *testing.T) {
	var v juryVectors
	moduleFixture(t, "jury-python-vectors.json", &v)
	commit, err := commitHash(v.CaseToken, v.Agent, auditorWins, v.Salt, v.RecordHash)
	if err != nil || commit != v.Commit || documentHash([]byte(v.Record)) != v.RecordHash {
		t.Fatalf("Commitment differs from the Python vector: %s, %v", commit, err)
	}
	token, err := seedTokenName(jurorPrefix, strings.Repeat("cd", 32)+"#300")
	if err != nil || token != v.JurorToken {
		t.Fatalf("Output 300 gives a different juror token: %s, %v", token, err)
	}
	j, _, err := decodeJuryDatum(juryHex(t, v.JurorDatum))
	if err != nil || j == nil || j.Agent != v.Agent || len(j.Open) != 1 || j.Open[0].Case != v.CaseToken {
		t.Fatalf("Wrong juror datum: %+v, %v", j, err)
	}
	_, c, err := decodeJuryDatum(juryHex(t, v.CaseDatum))
	if err != nil || c == nil || c.State != "Settling" || c.Share != 2_500_000 || c.Tally != (tally{Claimer: 1, Inconclusive: 1}) {
		t.Fatalf("Wrong case datum: %+v, %v", c, err)
	}
	if len(c.Ballots) != 3 || c.Ballots[0].Commit != v.Commit || c.Ballots[1].Status != "Revealed" || c.Ballots[2].Status != "Paid" || c.Ballots[1].Commit != "" || c.Ballots[2].Commit != "" {
		t.Fatalf("Wrong ballot layout: %+v", c.Ballots)
	}
	params, err := decodeJuryParams(juryHex(t, v.Params))
	if err != nil || outcome(tally{Auditor: 2}, params) != inconclusive || outcome(tally{Auditor: 2, Inconclusive: 1}, params) != auditorWins {
		t.Fatalf("Wrong quorum or majority: %v", err)
	}
	paramBytes, err := encodeJuryParams(params)
	if err != nil || hex.EncodeToString(paramBytes) != v.Params {
		t.Fatalf("Parameters differ from the Python manifest: %x, %v", paramBytes, err)
	}
	reveal, err := (jurySpend{onCase: true, action: caseReveal, token: v.JurorToken, vote: auditorWins, salt: v.Salt, record: v.RecordHash}).datum()
	if err != nil || hex.EncodeToString(reveal.Cbor()) != v.Reveal {
		t.Fatalf("CaseReveal differs from the Python vector: %x, %v", reveal.Cbor(), err)
	}
	if back, err := decodeJurySpend(juryHex(t, v.Reveal)); err != nil || back.action != caseReveal || !back.onCase || back.vote != auditorWins || back.record != v.RecordHash {
		t.Fatalf("Can't decode the CaseReveal vector: %+v, %v", back, err)
	}
	seed := strings.Repeat("cd", 32) + "#300"
	mint, err := (juryMint{action: mintRegister, seed: seed}).datum()
	if err != nil || hex.EncodeToString(mint.Cbor()) != v.Register {
		t.Fatalf("Register differs from the Python vector: %x, %v", mint.Cbor(), err)
	}
	if back, err := decodeJuryMint(juryHex(t, v.Register)); err != nil || back.action != mintRegister || back.seed != seed {
		t.Fatalf("Can't decode the Register vector: %+v, %v", back, err)
	}
}

func juryFixtureDeployment(t *testing.T, paramsCBOR string) (JuryDeployment, moduleFixtureOutput, map[string]any) {
	t.Helper()
	var blueprint struct{ CompiledCode string }
	moduleFixture(t, "jury-blueprint.json", &blueprint)
	var flat []byte
	if _, err := cbor.DecodeExact(juryHex(t, blueprint.CompiledCode), &flat); err != nil {
		t.Fatal(err)
	}
	program, err := syn.DecodeDeBruijn(flat)
	if err != nil {
		t.Fatal(err)
	}
	paramBytes := juryHex(t, paramsCBOR)
	paramData, err := p.Decode(paramBytes)
	if err != nil {
		t.Fatal(err)
	}
	program.Term = &syn.Apply[syn.DeBruijn]{Function: program.Term, Argument: &syn.Constant{Con: &syn.Data{Inner: paramData}}}
	flat, err = syn.Encode(program)
	if err != nil {
		t.Fatal(err)
	}
	script, err := cbor.Encode(flat)
	if err != nil {
		t.Fatal(err)
	}
	params, err := decodeJuryParams(paramBytes)
	if err != nil {
		t.Fatal(err)
	}
	listed := paramsJSON(params)
	for i, n := range params.numbers() {
		listed[juryParamFields[i+4]] = float64(n)
	}
	hash := common.PlutusV3Script(script).Hash().String()
	address := moduleFixtureAddress(t, common.AddressTypeScriptNone, hash, "")
	ref := strings.Repeat("e7", 32) + "#0"
	manifest := map[string]any{"format": juryFormat, "network": "mainnet", "params": listed, "params_cbor": paramsCBOR, "script_hash": hash,
		"address": address, "reference_script": ref, "time": "2026-11-09T12:00:00Z"}
	deployment, err := juryFromManifest(manifest, "reference fixture")
	if err != nil {
		t.Fatal(err)
	}
	row := moduleFixtureOutput{Ref: ref, Address: address, Lovelace: "300000000", Script: hex.EncodeToString(script)}
	return deployment, row, manifest
}

func juryFixtureOutput(t *testing.T, b ledger.Build, i int, policy, token string) moduleFixtureOutput {
	t.Helper()
	tx, err := builtTransaction(b.CBOR)
	if err != nil || tx.Id().String() != b.Hash || len(tx.WitnessSet.VkeyWitnesses.Items()) != 0 {
		t.Fatalf("Invalid unsigned body: %v", err)
	}
	out := tx.Outputs()[i]
	var hash common.Blake2b224
	if err := hash.UnmarshalText([]byte(policy)); err != nil {
		t.Fatal(err)
	}
	qty := out.Assets().Asset(hash, juryHex(t, token))
	if qty == nil || qty.String() != "1" || out.Datum() == nil {
		t.Fatalf("Output %d does not hold the unit and its inline datum", i)
	}
	return moduleFixtureOutput{Ref: fmt.Sprintf("%s#%d", b.Hash, i), Address: out.Address().String(),
		Lovelace: out.Amount().String(), Datum: hex.EncodeToString(out.Datum().Cbor()), Assets: map[string]string{policy + token: "1"}}
}

func juryFixtureMetadata(t *testing.T, tx *conway.ConwayTransaction, typ, expected string) {
	t.Helper()
	meta := tx.Metadata()
	if meta == nil {
		t.Fatal("Missing document metadata")
	}
	var labels map[uint64]struct {
		Version int      `cbor:"v"`
		Media   string   `cbor:"m"`
		Type    string   `cbor:"t"`
		Data    []string `cbor:"d"`
	}
	if _, err := cbor.DecodeExact(meta.Cbor(), &labels); err != nil {
		t.Fatal(err)
	}
	if d := labels[documentLabel]; d.Version != 1 || d.Type != typ || strings.Join(d.Data, "") != expected {
		t.Fatalf("Wrong label 22084 metadata: %+v", d)
	}
}

func TestJuryBuildsWithReferenceScript(t *testing.T) {
	var v juryVectors
	moduleFixture(t, "jury-python-vectors.json", &v)
	jury, script, manifest := juryFixtureDeployment(t, v.Params)
	m1, references := moduleMainnetReferences(t)
	refs := append(references, script)
	const hour = 3_600_000
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC).UnixMilli()
	controller := strings.Repeat("11", 32)
	owner := identity.KeyHash(controller)
	change := moduleFixtureAddress(t, common.AddressTypeKeyNone, owner, "")
	record, err := identity.Encode(identity.Record{
		Controller: controller, Lineage: identity.Lineage{Type: "Root"}, Status: identity.Status{Type: "Active"},
		Parties: []identity.Party{{Role: "Accountable", Signer: identity.Signer{Type: "ControllerSet"}, Rights: 3}},
	})
	if err != nil {
		t.Fatal(err)
	}
	identityRef := strings.Repeat("bd", 32) + "#0"
	refs = append(refs, moduleFixtureOutput{Ref: identityRef, Address: moduleFixtureAddress(t, common.AddressTypeScriptNone, m1.IdentityHash, ""),
		Lovelace: "10000000", Datum: hex.EncodeToString(record), Assets: map[string]string{m1.IdentityHash + v.Agent: "1"}})
	seed := strings.Repeat("f1", 32) + "#0"
	refs = append(refs, moduleFixtureOutput{Ref: seed, Address: change, Lovelace: "2000000000"},
		moduleFixtureOutput{Ref: strings.Repeat("f2", 32) + "#1", Address: change, Lovelace: "5000000"})
	client := func(extra ...moduleFixtureOutput) *provider.Client {
		return moduleFixtureClient(t, append(slices.Clone(refs), extra...), nil)
	}
	node := client()
	source := filepath.Join(t.TempDir(), "jury.json")
	b, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, b, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadJuryConfig(t.Context(), node, jurySources{Module1: "../../../packages/builder/test/fixtures/module1-mainnet-manifest.json", Juries: []string{source}}, m1.IdentityHash)
	if err != nil || cfg.Juries[0].Hash != jury.Hash {
		t.Fatalf("Can't verify the deployment against its references: %v", err)
	}
	if module1, jurors, err := cfg.ready(t.Context(), node); err != nil || !module1 || !jurors {
		t.Fatalf("Live Module-1 and jury references are not ready: %v", err)
	}
	broken := slices.Clone(refs)
	for i := range broken {
		if broken[i].Ref == m1.Params {
			broken[i].Datum = "d87980"
		}
	}
	if module1, jurors, err := cfg.ready(t.Context(), moduleFixtureClient(t, broken, nil)); err == nil || module1 || !jurors {
		t.Fatalf("Module-1 reported ready without its protocol datum: module1=%v jurors=%v error=%v", module1, jurors, err)
	}
	manifest["params"].(map[string]any)["slash"] = float64(1)
	if _, err := juryFromManifest(manifest, source); err == nil || !strings.Contains(err.Error(), "params.slash") {
		t.Fatalf("The listed parameters can disagree with the applied data: %v", err)
	}
	const prompt = `{"type":"vector-jury-prompt/1","instructions":"Decide one vote."}`
	registered, err := buildJuryRegister(t.Context(), node, &jury, change, v.Agent, []byte(prompt), "", jury.Params.BondMin, now, 0)
	if err != nil {
		t.Fatal(err)
	}
	jrow := juryFixtureOutput(t, registered.build, registered.index, jury.Hash, registered.token)
	wantToken, err := seedTokenName(jurorPrefix, seed)
	if err != nil || registered.seed != seed || registered.token != wantToken || registered.bond != 250_000_000 {
		t.Fatalf("Wrong registration: seed %s, token %s, bond %d, %v", registered.seed, registered.token, registered.bond, err)
	}
	tx, err := builtTransaction(registered.build.CBOR)
	if err != nil {
		t.Fatal(err)
	}
	juryFixtureMetadata(t, tx, "juror-prompt", prompt)

	_, k, err := decodeJuryDatum(juryHex(t, v.CaseDatum))
	if err != nil {
		t.Fatal(err)
	}
	now = registered.eligibleAt + hour
	k.State, k.Share, k.Ballots, k.Tally = "Open", 0, nil, tally{}
	k.OpenedAt, k.CommitEnd, k.RevealEnd, k.Deadline = now-hour, now+hour, now+3*hour, now+24*hour
	k.Fee = 3_000_000
	datum, err := encodeCaseDatum(*k)
	if err != nil {
		t.Fatal(err)
	}
	crow := moduleFixtureOutput{Ref: strings.Repeat("e1", 32) + "#1", Address: jury.Address,
		Lovelace: "4000000", Datum: hex.EncodeToString(datum.Cbor()), Assets: map[string]string{jury.Hash + v.CaseToken: "1"}}
	pv := voteParams{change: change, juror: registered.token, kase: v.CaseToken, vote: auditorWins, salt: v.Salt, recordHash: v.RecordHash, now: now}
	committed, err := buildJuryCommit(t.Context(), client(jrow, crow), &jury, pv)
	if err != nil {
		t.Fatal(err)
	}
	tx, err = builtTransaction(committed.build.CBOR)
	if err != nil {
		t.Fatal(err)
	}
	casePay := tx.Outputs()[committed.caseIndex].(*babbage.BabbageTransactionOutput)
	min, err := apollo.MinLovelacePostAlonzo(casePay, 4310)
	if err != nil || committed.caseLovelace != min+k.Fee || tx.Metadata() != nil || committed.commit != v.Commit {
		t.Fatalf("Commit reveals its record or pays the wrong minimum: %d, minimum %d + %d, commitment %s, %v",
			committed.caseLovelace, min, k.Fee, committed.commit, err)
	}
	jrow = juryFixtureOutput(t, committed.build, committed.jurorIndex, jury.Hash, registered.token)
	crow = juryFixtureOutput(t, committed.build, committed.caseIndex, jury.Hash, v.CaseToken)
	revealNode := client(jrow, crow)
	pv.now = k.CommitEnd + 60_000
	for _, inline := range []bool{true, false} {
		var record []byte
		var ref *string
		wantType, wantText := "juror-record", v.Record
		if inline {
			record = []byte(v.Record)
		} else {
			uri, err := documentURI(strings.Repeat("cd", 32))
			if err != nil {
				t.Fatal(err)
			}
			ref, wantType, wantText = &uri, "juror-record-ref", uri
		}
		prepared, err := prepareReveal(record, v.RecordHash, "", inline, ref)
		if err != nil {
			t.Fatal(err)
		}
		r, err := buildJuryReveal(t.Context(), revealNode, &jury, pv, prepared, inline)
		if err != nil {
			t.Fatal(err)
		}
		body, err := builtTransaction(r.build.CBOR)
		if err != nil {
			t.Fatal(err)
		}
		juryFixtureMetadata(t, body, wantType, wantText)
		if r.lo < k.CommitEnd || r.hi > k.RevealEnd || body.WitnessSet.WsRedeemers.Len() != 2 || r.commit != v.Commit {
			t.Fatalf("Reveal uses wrong script purposes, commitment, or time bounds")
		}
		j, _, err := decodeJuryDatum(body.Outputs()[r.jurorIndex].Datum().Cbor())
		if err != nil || j == nil || len(j.Open) != 0 || body.Outputs()[r.jurorIndex].Amount().Int64() != registered.bond {
			t.Fatalf("Reveal did not close the open vote and preserve the bond: %+v, %v", j, err)
		}
		_, c, err := decodeJuryDatum(body.Outputs()[r.caseIndex].Datum().Cbor())
		if err != nil || c == nil || c.Tally.Auditor != 1 || c.Ballots[0].Status != "Revealed" || c.Ballots[0].Vote != auditorWins || c.Ballots[0].Commit != "" {
			t.Fatalf("Reveal wrote the wrong case: %+v, %v", c, err)
		}
		wrong := pv
		wrong.vote = claimerWins
		if _, err := buildJuryReveal(t.Context(), revealNode, &jury, wrong, prepared, inline); err == nil || !strings.Contains(err.Error(), "do not give the commitment") {
			t.Fatalf("A reveal with the wrong vote reached the build: %v", err)
		}
		if !inline {
			jrow = juryFixtureOutput(t, r.build, r.jurorIndex, jury.Hash, registered.token)
		}
	}
	topup, err := buildJurorAction(t.Context(), client(jrow), &jury, change, registered.token, jurorTopUp, 25_000_000, pv.now, 0)
	if err != nil || topup.index == nil {
		t.Fatalf("Top-up refused: %v", err)
	}
	jrow = juryFixtureOutput(t, topup.build, *topup.index, jury.Hash, registered.token)
	if jrow.Lovelace != "275000000" {
		t.Fatalf("Top-up did not add exactly 25 AP3X: %s", jrow.Lovelace)
	}
	request, err := buildJurorAction(t.Context(), client(jrow), &jury, change, v.Agent, jurorRequestExit, 0, pv.now, 0)
	if err != nil || request.index == nil || request.juror.datum.ExitAfter == nil || *request.juror.datum.ExitAfter != request.hi+jury.Params.ExitNotice {
		t.Fatalf("Invalid exit request: %v", err)
	}
	jrow = juryFixtureOutput(t, request.build, *request.index, jury.Hash, registered.token)
	exit, err := buildJurorAction(t.Context(), client(jrow), &jury, change, registered.token, jurorExit, 0, *request.juror.datum.ExitAfter, 0)
	if err != nil || exit.index != nil || exit.lovelace != 275_000_000 {
		t.Fatalf("Exit refused or returned the wrong amount: %v", err)
	}
	body, err := builtTransaction(exit.build.CBOR)
	if err != nil {
		t.Fatal(err)
	}
	var policy common.Blake2b224
	if err := policy.UnmarshalText([]byte(jury.Hash)); err != nil {
		t.Fatal(err)
	}
	if burned := body.Body.AssetMint().Asset(policy, juryHex(t, registered.token)); burned == nil || burned.String() != "-1" {
		t.Fatalf("Exit did not burn the juror token: %v", burned)
	}
}

func TestJuryCasesReferenceReads(t *testing.T) {
	var v juryVectors
	moduleFixture(t, "jury-python-vectors.json", &v)
	jury, ref, _ := juryFixtureDeployment(t, v.Params)
	_, one, err := decodeJuryDatum(juryHex(t, v.CaseDatum))
	if err != nil {
		t.Fatal(err)
	}
	two, three := *one, *one
	three.Claim = claimPrefix + strings.Repeat("af", 28)
	three.Challenge = challengePrefix + strings.Repeat("a1", 28)
	case2, case3 := casePrefix+strings.Repeat("02", 28), casePrefix+strings.Repeat("03", 28)
	caseRow := func(c CaseDatum, token, id string) moduleFixtureOutput {
		raw, err := encodeCaseDatum(c)
		if err != nil {
			t.Fatal(err)
		}
		return moduleFixtureOutput{Ref: strings.Repeat(id, 32) + "#0", Address: jury.Address, Lovelace: "10000000",
			Datum: hex.EncodeToString(raw.Cbor()), Assets: map[string]string{jury.Hash + token: "1"}}
	}
	claApp := "vector-tx:cu8SkAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	evidence := "https://example.org/evidence.json"
	key := Credential{Type: "VerificationKey", Hash: strings.Repeat("33", 28)}
	cl, err := encodeClaimDatum(ClaimDatum{ClaimerDID: one.Claimer, ClaimerCredential: key, StorageURI: hex.EncodeToString([]byte(claApp)), State: "Open"})
	if err != nil {
		t.Fatal(err)
	}
	ch, err := encodeChallengeDatum(ChallengeDatum{ClaimRef: one.ClaimOut, AuditorDID: one.Auditor, AuditorCredential: key,
		EvidenceURI: hex.EncodeToString([]byte(evidence)), State: ChallengeState{Type: "PendingOracle"}, ClaimToken: one.Claim})
	if err != nil {
		t.Fatal(err)
	}
	koiosRow := func(ref string, raw []byte) map[string]any {
		hash, index, _ := strings.Cut(ref, "#")
		return map[string]any{"tx_hash": hash, "tx_index": json.Number(index), "is_spent": true, "inline_datum": map[string]string{"bytes": hex.EncodeToString(raw)}}
	}
	client := moduleFixtureClient(t, []moduleFixtureOutput{ref, caseRow(*one, v.CaseToken, "61"), caseRow(two, case2, "62"), caseRow(three, case3, "63")},
		func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/jury/cases":
				fmt.Fprintf(w, `{"cases":[{"case":%q,"canonical":false},{"case":%q,"canonical":true}]}`, v.CaseToken, strings.ToUpper(case2))
			case "/api/v1/utxo_info":
				var q struct {
					Refs []string `json:"_utxo_refs"`
					Ext  bool     `json:"_extended"`
				}
				if err := json.NewDecoder(r.Body).Decode(&q); err != nil || !q.Ext || !slices.Equal(q.Refs, []string{one.ClaimOut, one.ChallengeOut}) {
					t.Errorf("Wrong historical-output lookup: %+v, %v", q, err)
				}
				if err := json.NewEncoder(w).Encode([]map[string]any{koiosRow(one.ClaimOut, cl), koiosRow(one.ChallengeOut, ch)}); err != nil {
					t.Error(err)
				}
			default:
				t.Errorf("Unexpected read: %s", r.URL.Path)
				http.NotFound(w, r)
			}
		})
	read := func(f caseFilter) []map[string]any {
		t.Helper()
		text, err := readCasesText(t.Context(), client, []JuryDeployment{jury}, client.OgmiosURL, f, one.RevealEnd)
		if err != nil {
			t.Fatal(err)
		}
		_, raw, ok := strings.Cut(text, "```json\n")
		var rows []map[string]any
		if !ok || json.Unmarshal([]byte(strings.TrimSuffix(raw, "```")), &rows) != nil {
			t.Fatalf("Missing case JSON: %s", text)
		}
		return rows
	}
	rows := read(caseFilter{agent: v.Agent})
	if len(rows) != 3 {
		t.Fatalf("The juror filter hides a case that contains its ballot: %v", rows)
	}
	byToken := map[string]map[string]any{}
	for _, m := range rows {
		byToken[m["case_token"].(string)] = m
	}
	if a, b, c := byToken[v.CaseToken], byToken[case2], byToken[case3]; a["canonical"] != false || b["canonical"] != true || c["canonical"] != nil || c["canonical_note"] != "the marketplace indexer does not know this case yet" ||
		b["claim_uri"] != claApp || b["evidence_uri"] != evidence || a["phase"] != "settling" || a["share"] != "2500000" {
		t.Fatalf("Wrong canonical status, historical documents, or settlement amount: %v", rows)
	}
	if only := read(caseFilter{claim: three.Claim, challenge: three.Challenge}); len(only) != 1 || only[0]["case_token"] != case3 {
		t.Fatalf("Claim and challenge filters selected the wrong cases: %v", only)
	}
}
