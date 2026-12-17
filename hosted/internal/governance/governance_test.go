package governance

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const goldenSeed = "0b4015bd69ef9e93a7eafdc778433ea1d1acb4f8ab7b2efaa52990b65415e919"
const realProposal = "d8799f5820beff8204648e253cf84e71c9db1b04e717acac3e76630ad10e7215fb7362ee42d8799f581ce386a052aa32db44cf3224283503c617baff37304da0de7fdbf998d5ff5820c1c8d626ec01ed2ca8c469ef4c293d557546454cdab77f2b1786eb4eea12c292d87d805835697066733a2f2f516d5865726965697535765733554c62673272395241465254364a694b3545636f3532416a646734436a55655a7a1a017d78401b0000019dc115bea81a240c8400d879800080d87980ff"
const sampleParams = "d8799f1a017d78401a004c4b401a004c4b401a0f7314001a9032100005031a05265c00191b581907d01903e81a02faf0801a1dcd6500051b00000002540be4001913881a02932e001a240c84001a05f5e1001a1dcd65001a0bebc200ff"

func fromHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func datumFromHex(t *testing.T, s string) p.Data {
	t.Helper()
	d, err := p.Decode(fromHex(t, s))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestProposalTokenAndDatumMatchChain(t *testing.T) {
	// The first vector is a token minted by the previous deployment.
	// The other vectors come from the Module-6 reference client.
	ref := outputRef{goldenSeed, 0}
	for _, v := range []struct{ prefix, agent, name string }{
		{proposalPrefix, "", "70726f705f1a38676b49274bb694b9677f8b17af728bb4fca74bfd3572049bfe"},
		{critiquePrefix, "", "637269745f1a38676b49274bb694b9677f8b17af728bb4fca74bfd3572049bfe"},
		{endorsePrefix, strings.Repeat("a3", 32), "67656e645f476a5dee08c598b49ad026da95d25186a0360ab551f46a1c687588"},
	} {
		if got := refTokenName(v.prefix, ref, v.agent); got != v.name {
			t.Errorf("%s = %s, want %s", v.prefix, got, v.name)
		}
	}
	d, err := decodeProposal(datumFromHex(t, realProposal))
	if err != nil {
		t.Fatal(err)
	}
	params, err := decodeParameters(datumFromHex(t, sampleParams))
	if err != nil {
		t.Fatal(err)
	}
	if problems := proposalProblems(d, params, false); len(problems) != 0 {
		t.Fatalf("live proposal refused: %v", problems)
	}
	if d.state != "Open" || d.kind.name != "GeneralSuggestion" || d.stake != 25_000_000 {
		t.Fatalf("wrong decoded live proposal: %+v", d)
	}
	if roundTrip, err := p.Encode(d.data()); err != nil || hex.EncodeToString(roundTrip) != realProposal {
		t.Fatalf("changed proposal bytes: %x (%v)", roundTrip, err)
	}
	d.emergency = true
	if got := strings.Join(proposalProblems(d, params, false), " / "); !strings.Contains(got, "an Emergency proposal must be a ParameterChange or a ProtocolUpgrade") || !strings.Contains(got, "125.000000 AP3X") {
		t.Fatalf("wrong emergency refusal: %s", got)
	}
}

func TestActivityContinuationDoesNotReplaceDeclaredCredential(t *testing.T) {
	const fixture = "d8799f5820a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1a1d8799f581c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2c2cff021b0000019a876207a05820a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9a9ff"
	d, err := decodeActivity(datumFromHex(t, fixture))
	if err != nil {
		t.Fatal(err)
	}
	if token := activityTokenName(d.agent); token != "706163745ff65ecdfc7dc414d7816eb3b9248488094e00fb6b69e67da0509cb6" {
		t.Fatalf("wrong activity token %s", token)
	}
	node := &activityEntry{d: d}
	newKey := credential{hash: strings.Repeat("dd", 28)}
	lo := d.last + 86_400_000
	continued, err := nextActivity(node, node, newKey, d.agent, lo)
	if err != nil {
		t.Fatal(err)
	}
	if got := continued.continuing; got.count != 3 || got.last != lo || got.credential != d.credential || got.next != d.next || continued.fresh != nil {
		t.Fatalf("wrong activity continuation: %+v", continued)
	}
	newID := strings.Repeat("a3", 32)
	inserted, err := nextActivity(nil, node, newKey, newID, lo)
	if err != nil {
		t.Fatal(err)
	}
	if inserted.continuing.next != newID || inserted.continuing.count != d.count || inserted.continuing.last != d.last || inserted.fresh == nil || inserted.fresh.next != d.next || inserted.fresh.credential != newKey {
		t.Fatalf("wrong insertion after a predecessor: %+v", inserted)
	}
}

func TestDistinctPartiesRefusesSiblings(t *testing.T) {
	proposal, err := decodeProposal(datumFromHex(t, realProposal))
	if err != nil {
		t.Fatal(err)
	}
	parent := strings.Repeat("d0", 32)
	critic := identity.Record{Controller: strings.Repeat("d1", 32), Lineage: identity.Lineage{Type: "Subagent", Parent: parent}}
	proposer := identity.Record{Controller: strings.Repeat("d2", 32), Lineage: identity.Lineage{Type: "Subagent", Parent: parent}}
	key := credential{hash: strings.Repeat("dd", 28)}
	id := strings.Repeat("d3", 32)
	if got := strings.Join(distinctPartyProblems(nil, id, critic, key, proposal, proposer), "; "); got != "the agent and the proposer are subagents of the same parent" {
		t.Fatal(got)
	}
	critic.Lineage.Parent = strings.Repeat("e0", 32)
	if got := distinctPartyProblems(nil, id, critic, key, proposal, proposer); len(got) != 0 {
		t.Fatal(got)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPreviousProposalReadableWithoutConfiguration(t *testing.T) {
	d, err := readDeploymentFor(nil, "previous")
	if err != nil {
		t.Fatal(err)
	}
	c := &provider.Client{OgmiosURL: "https://node.invalid", HTTP: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		body := fmt.Sprintf(`{"result":[{"transaction":{"id":"01ac86ca226e1824762dec15a405bed9a67f99419f7ef283c3424964a23d2fb8"},"index":0,"address":%q,"value":{"ada":{"lovelace":27000000}},"datum":%q}]}`, d.proposal, realProposal)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}}
	text, err := browse(t.Context(), c, nil, browseArgs{Entity: "proposals", Deployment: "previous"})
	if err != nil || !strings.Contains(text, "# Improvement Proposals (1 found, previous deployment") || !strings.Contains(text, "GeneralSuggestion Proposal (Open)") {
		t.Fatalf("old proposal not readable: %s (%v)", text, err)
	}
	if _, err := browse(t.Context(), nil, nil, browseArgs{Entity: "proposals"}); err == nil || err.Error() != notConfigured {
		t.Fatalf("current deployment refusal: %v", err)
	}
}

func TestDocumentPublicationCommitsCanonicalBodyAndCID(t *testing.T) {
	const canonical = `{"2":1,"10":2,"b":"😀/\\","a":"<>&","z":0,"lone":"\ud800","f":null,"n":1e-7}`
	methods := ""
	files := filebase{access: "fixture-id", secret: "fixture-secret", bucket: "ipfs-fixture", http: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		methods += req.Method + " "
		if req.URL.Host != "s3.filebase.com" || !strings.HasPrefix(req.URL.Path, "/ipfs-fixture/proposal-") || !strings.HasSuffix(req.URL.Path, ".json") {
			t.Fatalf("wrong Filebase object: %s", req.URL)
		}
		if auth := req.Header.Get("Authorization"); !strings.Contains(auth, "/us-east-1/s3/aws4_request") || !strings.Contains(auth, "Signature=") {
			t.Fatalf("not an S3 signed request: %s", auth)
		}
		headers := make(http.Header)
		if req.Method == http.MethodPut {
			defer req.Body.Close()
			raw, err := io.ReadAll(req.Body)
			if err != nil || string(raw) != canonical {
				t.Fatalf("wrong canonical JSON: %s (%v)", raw, err)
			}
		} else {
			headers.Set("X-Amz-Meta-Cid", "bafytest")
		}
		return &http.Response{StatusCode: 200, Header: headers, Body: http.NoBody}, nil
	})}}
	input := `{"b":"\uD83d\uDE00\/\u005c","10":2,"a":"\u003c>&","2":1,"z":-0,"lone":"\uD800","f":1e1000,"\u006e":1,"n":0.00000010}`
	d, err := files.prepare("proposal", input, "", "")
	if err != nil {
		t.Fatal(err)
	}
	published, err := files.publish(context.Background(), "proposal", d)
	if err != nil || published.uri != "ipfs://bafytest" || methods != "PUT HEAD " {
		t.Fatalf("document publication: %+v, %v, %s", published, err, methods)
	}
	if _, err := files.prepare("proposal", strings.Repeat("[", maxDocumentDepth+1)+"null"+strings.Repeat("]", maxDocumentDepth+1), "", ""); err == nil {
		t.Fatal("deep document could reach Filebase")
	}
}
