package jury

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

func TestDocumentChunkVectors(t *testing.T) {
	var fixture struct {
		Input  map[string]string   `json:"chunk_inputs"`
		Chunks map[string][]string `json:"chunks"`
	}
	moduleFixture(t, "jury-python-vectors.json", &fixture)
	for name, text := range fixture.Input {
		t.Run(name, func(t *testing.T) {
			metadata, err := documentMetadata([]byte(text), "claim", "")
			if err != nil {
				t.Fatal(err)
			}
			chunks := metadata["d"].([]any)
			want := fixture.Chunks[name]
			if len(chunks) != len(want) || !slices.EqualFunc(chunks, want, func(x any, y string) bool { return x == y }) {
				t.Fatalf("Chunks %q do not match Python %q", chunks, want)
			}
		})
	}
	if _, err := txHashOfURI("vector-tx:cu8SkAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAB"); err == nil {
		t.Fatal("Non-canonical base64url tail bits were accepted")
	}
	if _, err := documentMetadata([]byte(`{"bad":"\u0000"}`), "claim", ""); err == nil || !strings.Contains(err.Error(), "U+0000") {
		t.Fatalf("Indexer-unsafe document was accepted: %v", err)
	}
}

func TestDocumentMainnetFixtureAndPublishReadback(t *testing.T) {
	var fixture struct {
		TxHash, DocumentHash string
		Koios                []json.RawMessage
		Blockfrost           []struct {
			Metadata string
			CBOR     string `json:"cbor_metadata"`
		}
	}
	moduleFixture(t, "jury-document-mainnet.json", &fixture)
	const wallet = "addr1v9724kkjrw5j072u0v7wzl47zvejz362hey9ygy8e4j3mcsclvtyg"
	var mu sync.Mutex
	var publishedHash, publishedCBOR string
	var requests []string
	c := moduleFixtureClient(t, []moduleFixtureOutput{{Ref: strings.Repeat("91", 32) + "#0", Address: wallet, Lovelace: "15118907"}}, func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Hashes []string `json:"_tx_hashes"`
		}
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Hashes) != 1 {
			t.Errorf("Invalid Koios request: %+v (%v)", input, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, r.URL.Path)
		var rows any
		switch {
		case r.URL.Path == "/api/v1/tx_metadata" && input.Hashes[0] == fixture.TxHash:
			rows = fixture.Koios
		case r.URL.Path == "/api/v1/tx_metadata" && input.Hashes[0] == publishedHash:
			rows = []map[string]any{{"tx_hash": publishedHash, "metadata": nil}}
		case r.URL.Path == "/api/v1/tx_cbor" && input.Hashes[0] == publishedHash:
			rows = []map[string]string{{"tx_hash": publishedHash, "cbor": publishedCBOR}}
		default:
			t.Errorf("Unexpected Koios request: %s %+v", r.URL.Path, input)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if err := json.NewEncoder(w).Encode(rows); err != nil {
			t.Error(err)
		}
	})
	uri, err := documentURI(fixture.TxHash)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := readDocument(t.Context(), c, uri)
	if err != nil || doc.hash != fixture.DocumentHash || len(doc.bytes) != 385 || doc.typ == nil || *doc.typ != "claim" || doc.mediaType == nil || *doc.mediaType != "application/json" {
		t.Fatalf("Koios mainnet document: %+v, error %v", doc, err)
	}
	// Blockfrost gives the labelled map as hex and as hex with the \x prefix.
	for _, encoded := range []string{fixture.Blockfrost[0].Metadata, fixture.Blockfrost[0].CBOR} {
		label, err := documentLabelOfMetadatum(encoded, fixture.TxHash)
		if err != nil {
			t.Fatal(err)
		}
		fromCBOR, err := metadatumDocument(label, fixture.TxHash)
		if err != nil || !bytes.Equal(fromCBOR.bytes, doc.bytes) || fromCBOR.chunks != 7 || fromCBOR.typ != "claim" {
			t.Fatalf("Blockfrost mainnet document: %+v, error %v", fromCBOR, err)
		}
	}
	tools := make(map[string]server.Handler)
	RegisterModule(tools, c, nil)
	input, err := json.Marshal(map[string]string{"changeAddress": wallet, "base64": base64.StdEncoding.EncodeToString(doc.bytes), "type": "claim"})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := tools["vector_build_document_publish"](t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	_, cborBlock, ok := strings.Cut(answer, "**Unsigned TX CBOR:**\n```\n")
	if !ok {
		t.Fatalf("Publish did not return an unsigned transaction: %s", answer)
	}
	txCBOR, _, _ := strings.Cut(cborBlock, "\n```")
	tx, err := decodeDocumentTx(txCBOR)
	if err != nil {
		t.Fatal(err)
	}
	txHash := tx.Id().String()
	publishedURI, err := documentURI(txHash)
	if err != nil {
		t.Fatal(err)
	}
	if len(tx.Collateral()) != 0 || tx.Body.TxAuxDataHash == nil || tx.AuxiliaryData() == nil || *tx.Body.TxAuxDataHash != common.Blake2b256Hash(tx.AuxiliaryData().Cbor()) || !strings.Contains(answer, publishedURI) {
		t.Fatal("Published transaction must bind its metadata and return its URI without requiring collateral")
	}
	mu.Lock()
	publishedHash, publishedCBOR = txHash, txCBOR
	mu.Unlock()
	readBack, err := tools["vector_get_document"](t.Context(), json.RawMessage(`{"uri":"`+publishedURI+`","expected_hash":"`+strings.ToUpper(fixture.DocumentHash)+`"}`))
	if err != nil || !strings.Contains(readBack, "**Hash check:** MATCH") || !strings.Contains(readBack, "\n```\n"+string(doc.bytes)+"\n```") {
		t.Fatalf("Published document did not read back exactly: %s (%v)", readBack, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"/api/v1/tx_metadata", "/api/v1/tx_metadata", "/api/v1/tx_cbor"}; !slices.Equal(requests, want) {
		t.Fatalf("Document sources: %v, want %v", requests, want)
	}
}

func TestDocumentFetchRefusesPrivateAndOverNestedInput(t *testing.T) {
	if _, err := readDocument(t.Context(), nil, "https://127.0.0.1/document"); !errors.Is(err, outbound.ErrPrivateAddress) {
		t.Fatalf("Private document host not refused: %v", err)
	}
	if _, err := documentLabelOfMetadatum("a1195644"+strings.Repeat("81", 64)+"00", strings.Repeat("ab", 32)); err == nil || !strings.Contains(err.Error(), "does not decode") {
		t.Fatalf("Over-nested metadata not refused: %v", err)
	}
}

func TestDocumentHTTPSUTF8(t *testing.T) {
	// An incomplete sequence is one replacement. Two invalid lead bytes
	// each get their own replacement. A valid BOM stays in the hashed text.
	raw := []byte{0xe2, 0x82, 'x', 0xff, 0xff, 0xef, 0xbb, 0xbf}
	if got, want := string(fetchDocumentUTF8(raw)), "\ufffdx\ufffd\ufffd\ufeff"; got != want {
		t.Fatalf("HTTPS document text %q, want %q", got, want)
	}
}
