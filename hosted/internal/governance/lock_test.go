package governance

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const (
	govEpoch          = 915148800 // 1999-01-01, before synctest's wall clock.
	govNow      int64 = 1_773_000_000_123
	govDocument       = `{"title":"Test"}`
	govCID            = "bafygovernance"
)

type govTestOutput struct {
	Transaction struct {
		ID string `json:"id"`
	} `json:"transaction"`
	Index   int                         `json:"index"`
	Address string                      `json:"address"`
	Value   map[string]map[string]int64 `json:"value"`
	Datum   string                      `json:"datum,omitempty"`
	Script  map[string]string           `json:"script,omitempty"`
}

type govFixture struct {
	g                         govDeployment
	i                         deployment.Deployment
	c                         *provider.Client
	wallet, id, key           string
	paramsOutput, crossOutput *govTestOutput
	refOutputs                [len(govRefEnv)]*govTestOutput
	start                     string
	clockDelay                time.Duration
}

func fixtureGovernance(t *testing.T) *govFixture {
	t.Helper()
	wallet, err := common.NewAddressFromParts(common.AddressTypeKeyNone, common.AddressNetworkMainnet, make([]byte, 28), nil)
	if err != nil {
		t.Fatal(err)
	}
	controller := strings.Repeat("ad", 32)
	w := &govFixture{wallet: wallet.String(), id: strings.Repeat("ac", 32), key: identity.KeyHash(controller),
		start: time.Unix(govEpoch, 0).UTC().Format(time.RFC3339)}
	w.i.IdentityHash = strings.Repeat("37", 28)
	w.i.IdentityAddress = scriptAddress(parseHash(w.i.IdentityHash))
	g := &w.g
	g.recordPolicy = parseHash(strings.Repeat("11", 28))
	g.refsPolicy = parseHash(strings.Repeat("22", 28))
	g.params, g.crossRefs = scriptAddress(g.recordPolicy), scriptAddress(g.refsPolicy)
	var outputs []*govTestOutput
	add := func(ada int64, address, policy, name, datum string) *govTestOutput {
		u := &govTestOutput{Index: len(outputs), Address: address, Datum: datum,
			Value: map[string]map[string]int64{"ada": {"lovelace": ada}}}
		u.Transaction.ID = strings.Repeat("7b", 32)
		if policy != "" {
			u.Value[policy] = map[string]int64{name: 1}
		}
		outputs = append(outputs, u)
		return u
	}
	add(100_000_000, w.wallet, "", "", "")
	for i := range g.scripts {
		script := common.PlutusV3Script{0x41, byte(i)}
		g.scripts[i] = script.Hash()
		u := add(2_000_000, g.params, "", "", "")
		u.Script = map[string]string{"language": "plutus:v3", "cbor": hex.EncodeToString(script)}
		w.refOutputs[i] = u
		g.refs[i] = fmt.Sprintf("%s#%d", u.Transaction.ID, u.Index)
	}
	g.proposal = scriptAddress(g.scripts[proposalSpend])
	g.critique = scriptAddress(g.scripts[critiqueSpend])
	g.endorsement = scriptAddress(g.scripts[endorsementSpend])
	encode := func(d p.Data) string {
		raw, err := p.Encode(d)
		if err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(raw)
	}
	w.paramsOutput = add(2_000_000, g.params, g.recordPolicy.String(), utf8Hex(paramsRecordName), sampleParams)
	w.crossOutput = add(2_000_000, g.crossRefs, g.refsPolicy.String(), "00", encode(p.Constr(0,
		p.Bytes(g.scripts[proposalSpend].String()), p.Bytes(g.scripts[critiqueSpend].String()), p.Bytes(g.scripts[proposalMint].String()),
		p.Bytes(g.scripts[critiqueMint].String()), p.Bytes(g.scripts[endorsementSpend].String()))))
	head := activityDatum{credential: credential{hash: strings.Repeat("00", 28)}}
	add(2_000_000, g.proposal, g.recordPolicy.String(), utf8Hex(activityRecordName), encode(head.data()))
	seed := outputRef{goldenSeed, 0}
	add(27_000_000, g.proposal, g.scripts[proposalMint].String(), refTokenName(proposalPrefix, seed, ""), realProposal)
	proposer, err := decodeProposal(datumFromHex(t, realProposal))
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range [][2]string{{w.id, controller}, {proposer.proposer, strings.Repeat("bc", 32)}} {
		raw, err := identity.Encode(identity.Record{Controller: agent[1], Lineage: identity.Lineage{Type: "Root"}, Status: identity.Status{Type: "Active"},
			Parties: []identity.Party{{Role: "Accountable", Signer: identity.Signer{Type: "ControllerSet"}, Rights: 3}}})
		if err != nil {
			t.Fatal(err)
		}
		add(3_000_000, w.i.IdentityAddress, w.i.IdentityHash, agent[0], hex.EncodeToString(raw))
	}

	params := fixtureGovernanceParameters(t)
	w.c = &provider.Client{OgmiosURL: "https://node.invalid", KoiosURL: "https://koios.invalid", HTTP: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		reply := func(data any) (*http.Response, error) {
			raw, err := json.Marshal(data)
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw)))}, err
		}
		if req.URL.Path == "/api/v1/asset_utxos" {
			return reply([]any{})
		}
		var rpc struct {
			Method string `json:"method"`
			Params struct {
				Addresses  []string        `json:"addresses"`
				References []govTestOutput `json:"outputReferences"`
			} `json:"params"`
		}
		if err := json.NewDecoder(req.Body).Decode(&rpc); err != nil {
			return nil, err
		}
		var result any
		switch rpc.Method {
		case "queryLedgerState/protocolParameters":
			result = params
		case "queryNetwork/startTime":
			if w.clockDelay > 0 {
				time.Sleep(w.clockDelay)
			}
			result = w.start
		case "queryLedgerState/utxo":
			rows := make([]*govTestOutput, 0)
			for _, row := range outputs {
				if slices.Contains(rpc.Params.Addresses, row.Address) || slices.ContainsFunc(rpc.Params.References, func(ref govTestOutput) bool {
					return ref.Transaction == row.Transaction && ref.Index == row.Index
				}) {
					rows = append(rows, row)
				}
			}
			result = rows
		default:
			return nil, fmt.Errorf("unexpected RPC %s", rpc.Method)
		}
		return reply(map[string]any{"result": result})
	})}}
	return w
}

func fixtureGovernanceParameters(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("../../../packages/builder/test/fixtures/protocol-params.fixture.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Models json.RawMessage `json:"costModels"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	return map[string]any{
		"version": map[string]int{"major": 10}, "minFeeCoefficient": 45, "minFeeConstant": 156253,
		"maxTransactionSize": 16384, "maxValueSize": 5000, "stakeCredentialDeposit": 500_000_000,
		"stakePoolDeposit": 5_000_000_000_000, "minUtxoDepositCoefficient": 4310, "maxCollateralInputs": 3, "collateralPercentage": 150,
		"scriptExecutionPrices":           map[string]string{"memory": "577/10000", "cpu": "721/10000000"},
		"maxExecutionUnitsPerTransaction": map[string]int64{"memory": 16_000_000, "cpu": 10_000_000_000},
		"plutusCostModels":                fixture.Models,
	}
}

func (w *govFixture) args(k positionKind) buildArgs {
	return buildArgs{ChangeAddress: w.wallet, AgentDID: did(w.id), CredentialKeyHash: new(strings.ToUpper(w.key)),
		ValidMinutes: 1, Stake: float64(k.minimum), ProposalType: "GeneralSuggestion", ProposalTxHash: goldenSeed, CritiqueType: "Amendment"}
}

func (w *govFixture) call(t *testing.T, args buildArgs, k positionKind, spend bool) string {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	text, err := buildHandler(w.c, &w.i, &w.g, filebase{}, k, spend)(t.Context(), raw)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func govFilebase(f roundTripFunc) filebase {
	return filebase{access: "test-id", secret: "test-secret", bucket: "ipfs-fixture", http: &http.Client{Transport: f}}
}

func TestGovernanceLocksUseDeclaredCredentialAndFinalDocument(t *testing.T) {
	w := fixtureGovernance(t)
	for _, tc := range []struct {
		name      string
		kind      positionKind
		automatic bool
	}{
		{"manual-proposal", proposalKind, false},
		{"automatic-proposal", proposalKind, true},
		{"automatic-critique", critiqueKind, true},
		{"endorsement", endorseKind, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uploads := 0
			files := govFilebase(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				uploads++
				return &http.Response{StatusCode: 200, Header: http.Header{"X-Amz-Version-Id": {govCID}}, Body: http.NoBody}, nil
			})
			args := w.args(tc.kind)
			wantHash, wantURI, wantUploads := strings.Repeat("ab", 32), "ipfs://manual", 0
			if tc.automatic {
				wantHash, wantURI, wantUploads = common.Blake2b256Hash([]byte(govDocument)).String(), "ipfs://"+govCID, 1
				if tc.kind == proposalKind {
					args.ProposalDocument = govDocument
				} else {
					args.CritiqueDocument = govDocument
				}
			} else if tc.kind == proposalKind {
				args.ProposalHash, args.StorageURI = new(strings.ToUpper(wantHash)), &wantURI
			}
			b := builder{ctx: t.Context(), c: w.c, i: &w.i, g: &w.g, filebase: files}
			lock, err := b.buildLock(tc.kind, args, govNow)
			if err != nil {
				t.Fatal(err)
			}
			if uploads != wantUploads {
				t.Fatalf("Filebase requests = %d, want %d", uploads, wantUploads)
			}
			tx, err := conway.NewConwayTransactionFromCbor(fromHex(t, lock.CBOR))
			if err != nil {
				t.Fatal(err)
			}
			data := tx.Outputs()[lock.index].Datum().Data
			wantCredential := credential{hash: w.key}
			wantAt := govNow/1000*1000 - 60_000
			switch tc.kind {
			case proposalKind:
				d, err := decodeProposal(data)
				if err != nil || d.credential != wantCredential || d.hash != wantHash || d.uri != utf8Hex(wantURI) || d.at != wantAt {
					t.Fatalf("wrong proposal datum: %+v (%v)", d, err)
				}
			case critiqueKind:
				d, err := decodeCritique(data)
				if err != nil || d.credential != wantCredential || d.hash != wantHash || d.suggested != wantHash || d.uri != utf8Hex(wantURI) || d.at != wantAt {
					t.Fatalf("wrong critique datum: %+v (%v)", d, err)
				}
			case endorseKind:
				d, err := decodeEndorsement(data)
				if err != nil || d.credential != wantCredential || d.at != wantAt {
					t.Fatalf("wrong endorsement datum: %+v (%v)", d, err)
				}
			}
		})
	}
}

func TestGovernanceDocumentRefusalsPrecedeFilebase(t *testing.T) {
	w := fixtureGovernance(t)
	for _, tc := range []struct {
		name, want                        string
		kind                              positionKind
		hash, uri                         *string
		automatic, noFilebase, undeclared bool
	}{
		{name: "manual hash before URI", kind: proposalKind, want: "proposalHash must be 64 hex characters"},
		{name: "manual URI required", kind: critiqueKind, hash: new(strings.Repeat("ab", 32)), want: "storageUri is required"},
		{name: "empty automatic critique hash", kind: critiqueKind, automatic: true, hash: new(""), want: "critique_hash is not 32 bytes"},
		{name: "empty automatic proposal hash", kind: proposalKind, automatic: true, hash: new(""), want: "proposal_hash is not 32 bytes"},
		{name: "empty automatic proposal URI", kind: proposalKind, automatic: true, uri: new(""), want: "storage_uri is empty"},
		{name: "undeclared before Filebase config", kind: proposalKind, automatic: true, noFilebase: true, undeclared: true, want: "is not a declared credential"},
		{name: "eligible document needs Filebase config", kind: critiqueKind, automatic: true, noFilebase: true, want: "Filebase not configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := govFilebase(func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				t.Fatalf("refused lock reached Filebase with %s", req.Method)
				return nil, errors.New("unexpected Filebase request")
			})
			if tc.noFilebase {
				files.bucket = ""
			}
			args := w.args(tc.kind)
			args.StorageURI = tc.uri
			if tc.undeclared {
				args.CredentialKeyHash = new(strings.Repeat("BE", 28))
			}
			text := ""
			if tc.automatic {
				text = govDocument
			}
			if tc.kind == proposalKind {
				args.ProposalHash, args.ProposalDocument = tc.hash, text
			} else {
				args.CritiqueHash, args.CritiqueDocument = tc.hash, text
			}
			b := builder{ctx: t.Context(), c: w.c, i: &w.i, g: &w.g, filebase: files}
			if _, err := b.buildLock(tc.kind, args, govNow); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want %q, got %v", tc.want, err)
			}
		})
	}
}

func TestGovernanceWindowStartsAfterChainClock(t *testing.T) {
	w := fixtureGovernance(t)
	synctest.Test(t, func(t *testing.T) {
		w.clockDelay = 2 * time.Minute
		args := w.args(proposalKind)
		args.ProposalHash, args.StorageURI = new(strings.Repeat("ab", 32)), new("ipfs://manual")
		wantEnd := time.Now().Add(w.clockDelay + time.Minute).Unix()
		text := w.call(t, args, proposalKind, false)
		_, block, ok := strings.Cut(text, "**Unsigned TX CBOR:**\n```\n")
		if !ok {
			t.Fatal(text)
		}
		wire, _, _ := strings.Cut(block, "\n```")
		tx, err := conway.NewConwayTransactionFromCbor(fromHex(t, wire))
		if err != nil {
			t.Fatal(err)
		}
		if end := int64(tx.TTL()) + govEpoch; end != wantEnd {
			t.Fatalf("lock expires at %d, want %d", end, wantEnd)
		}
	})
	w.clockDelay, w.start = 0, "1999-01-01T00:00:00.001Z"
	args := w.args(proposalKind)
	args.LockTxHash = strings.Repeat("ab", 32)
	if text := w.call(t, args, proposalKind, true); !strings.Contains(text, "is not a whole number of seconds") {
		t.Fatalf("creation must check the clock before looking for the lock: %s", text)
	}
}

func TestFilebaseHeadFailureRecordsBothRequests(t *testing.T) {
	files := govFilebase(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodHead {
			return nil, errors.New("unreachable")
		}
		defer req.Body.Close()
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	stats := observe.New()
	ctx, call := stats.Begin(t.Context(), buildPrefix+"proposal_lock")
	if _, err := files.publish(ctx, "proposal", document{upload: govDocument}); err == nil || err.Error() != "Filebase HEAD: network error" {
		t.Fatalf("wrong publication error: %v", err)
	}
	call.Finish(observe.Refusal) // The handler returns the error as text.
	var metrics strings.Builder
	stats.Write(&metrics, 0, 0)
	if got := metrics.String(); !strings.Contains(got, "\nvector_mcp_upstream_seconds_count{family=\"build\"} 2\n") ||
		!strings.Contains(got, "\nvector_mcp_calls_total{family=\"build\",outcome=\"error\"} 1\n") {
		t.Fatal("Filebase requests or failure missing in metrics")
	}
}

func TestGovernanceReadinessRequiresLiveRecordsAndScripts(t *testing.T) {
	w := fixtureGovernance(t)
	if err := w.g.checkReady(t.Context(), w.c); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		row  *govTestOutput
		want string
	}{{w.paramsOutput, "No GovernanceParams"}, {w.crossOutput, "No CrossRefs"}} {
		saved := tc.row.Datum
		tc.row.Datum = ""
		if err := w.g.checkReady(t.Context(), w.c); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("readiness did not refuse the missing record: %v", err)
		}
		tc.row.Datum = saved
	}
	w.refOutputs[critiqueMint].Script = w.refOutputs[proposalMint].Script
	if err := w.g.checkReady(t.Context(), w.c); err == nil || !strings.Contains(err.Error(), "holds script") {
		t.Fatalf("readiness accepted the wrong reference script: %v", err)
	}
}
