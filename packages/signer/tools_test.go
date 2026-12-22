package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/blake2b"
)

// No tool takes key material, a path, a URL or a limit. The identity tools
// report the configured key.
func TestToolsAndIdentity(t *testing.T) {
	t.Parallel()
	key := rawKey(t, 0x51)
	s := start(t, key, filepath.Join(t.TempDir(), "audit.json"))

	const (
		draft  = `"$schema":"http://json-schema.org/draft-07/schema#"`
		empty  = `{"type":"object","properties":{},` + draft + `}`
		withTx = `{"type":"object","properties":{"txCbor":{"type":"string"}},"required":["txCbor"],` + draft + `}`
	)
	want := map[string]any{}
	for name, schema := range map[string]string{
		"vector_signer_decode_transaction": withTx, "vector_signer_get_address": empty,
		"vector_signer_get_public_key": empty, "vector_signer_get_spend_limits": empty, "vector_signer_sign": withTx,
	} {
		var value any
		if err := json.Unmarshal([]byte(schema), &value); err != nil {
			t.Fatal(err)
		}
		want[name] = value
	}
	list, err := s.client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, tool := range list.Tools {
		schema := tool.InputSchema.(map[string]any)
		if argument, ok := schema["properties"].(map[string]any)["txCbor"].(map[string]any); ok {
			delete(argument, "description") // Prose can change.
		}
		got[tool.Name] = schema
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tools: %v", got)
	}

	contains(t, s.call("get_address", nil), "Signer address: "+key.text+"\n")
	contains(t, s.call("get_public_key", nil), fmt.Sprintf("Public key (Ed25519, hex): %x\nKey hash (blake2b-224, hex): %x\nAddress: %s", key.public, key.hash, key.text))

	for _, tc := range []struct {
		tool      string
		arguments any
	}{
		{"sign", nil},
		{"sign", map[string]any{"txCbor": 7}},
		{"decode_transaction", map[string]any{"txCbor": nil}},
		{"decode_transaction", map[string]any{"cbor": "00"}},
		{"get_address", []string{}},
	} {
		text, isError := s.answer(tc.tool, tc.arguments)
		if !isError || text != "MCP error -32602: Invalid arguments for tool vector_signer_"+tc.tool {
			t.Errorf("%s %v: %v %q", tc.tool, tc.arguments, isError, text)
		}
	}
}

func TestSignAddsOneWitness(t *testing.T) {
	t.Parallel()
	key, other := rawKey(t, 0x51), rawKey(t, 0x52)
	s := start(t, key, filepath.Join(t.TempDir(), "audit.json"))

	// An indefinite map with the fee first and eight bytes wide: a signer that
	// encodes the body again cannot keep these bytes.
	body := slices.Concat(
		[]byte{0xbf, 0x02, 0x1b, 0, 0, 0, 0, 0, 0x03, 0x0d, 0x40}, // 200000
		[]byte{0x00}, encode(inputSet(utxo{0xaa, 0})),
		[]byte{0x01}, encode([]output{to(key.address, 4_000_000)}),
		[]byte{0xff})
	hash := blake2b.Sum256(body)
	aux := encode(map[uint64]any{1: "memo"})
	foreign := []any{other.public, ed25519.Sign(other.private, hash[:])}

	for _, tc := range []struct {
		name      string
		witnesses map[uint64]any
		others    int
	}{
		{"unsigned", map[uint64]any{}, 0},
		{"signed by another key", map[uint64]any{0: []any{foreign}}, 1},
	} {
		unsigned := hex.EncodeToString(slices.Concat([]byte{0x84}, body, encode(tc.witnesses), []byte{0xf4}, aux))
		answer := s.sign(unsigned)
		contains(t, answer, fmt.Sprintf("Hash: %x\n", hash), fmt.Sprintf("Vkey witnesses: %d (%d of other keys", tc.others+1, tc.others))
		signed := signedCBOR(t, answer)
		items := parts(t, signed)
		if !bytes.Equal(items[0], body) || !bytes.Equal(items[2], []byte{0xf4}) || !bytes.Equal(items[3], aux) {
			t.Fatalf("%s: the body, is_valid=false or the auxiliary data changed: %s", tc.name, signed)
		}
		witnesses := vkeys(t, signed)
		if len(witnesses) != tc.others+1 || !verified(witnesses[tc.others], key.public, hash[:]) {
			t.Fatalf("%s: want %d witnesses, the last one a signature of this key: %s", tc.name, tc.others+1, signed)
		}
		if tc.others == 1 && !bytes.Equal(witnesses[0], encode(foreign)) {
			t.Fatalf("%s: the other witness did not stay first and unchanged: %s", tc.name, signed)
		}
		// A second signature by this key changes nothing. Upper-case hex is the same transaction.
		if again := signedCBOR(t, s.sign(strings.ToUpper(signed))); again != signed {
			t.Fatalf("%s: signed again:\n%s\n%s", tc.name, signed, again)
		}
		// The preview names who signed already.
		signers := fmt.Sprintf("%x", key.hash)
		if tc.others == 1 {
			signers = fmt.Sprintf("%x, %x", other.hash, key.hash)
		}
		contains(t, s.preview(signed), fmt.Sprintf("Vkey witnesses already present: %d (key hashes %s, this signer's key among them)", tc.others+1, signers))
	}
}

// The preview tool has no signing capability: it records nothing, commits
// nothing and returns no signature.
func TestPreviewSignsNothing(t *testing.T) {
	t.Parallel()
	key := rawKey(t, 0x51)
	dir := t.TempDir()
	s := start(t, key, filepath.Join(dir, "audit.json"))
	tx := payment(key.address, 4_000_000)
	signature := hex.EncodeToString(ed25519.Sign(key.private, bodyHash(t, tx)))

	preview := s.preview(tx)
	// It shows a person what the signature would move.
	contains(t, preview, "would be ALLOWED", "**Net outflow: 0.200000 AP3X**", "0. [change]   4.000000 AP3X\n     "+key.text)
	if strings.Contains(strings.ToLower(preview), signature) {
		t.Fatalf("the preview holds a signature:\n%s", preview)
	}
	contains(t, s.limits(), "Committed today: 0.000000 AP3X", "No decisions recorded yet.")
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("the preview wrote a file: %v %v", files, err)
	}
	// The check above is real: these are the bytes of the signature.
	contains(t, signedCBOR(t, s.sign(tx)), signature)
}

func TestPolicyRefusals(t *testing.T) {
	t.Parallel()
	key := rawKey(t, 0x51)
	log := filepath.Join(t.TempDir(), "audit.json")
	s := start(t, key, log)

	contains(t, s.sign("not-hex"), "REFUSED. Transaction could not be decoded")
	contains(t, s.sign("00"), "REFUSED. Transaction could not be decoded")
	contains(t, s.preview("00"), "Could not decode the transaction: ")
	contains(t, s.limits(), "No decisions recorded yet.")
	absent(t, log)

	const reason = "Net outflow 150.200000 AP3X exceeds the per-transaction limit of 100.000000 AP3X."
	tx := payment(stranger, 150_000_000)
	answer := s.sign(tx)
	contains(t, answer, "REFUSED. "+reason)
	if strings.Contains(answer, "```") {
		t.Fatalf("a refusal holds a transaction:\n%s", answer)
	}
	contains(t, s.preview(tx), "0. [outgoing] 150.000000 AP3X", "would be REFUSED - "+reason)
	contains(t, s.limits(), "Committed today: 0.000000 AP3X",
		fmt.Sprintf(" REFUSED 150.200000 AP3X %x... (%s)", bodyHash(t, tx)[:8], reason))
	if got := decisions(t, log); !slices.Equal(got, []string{"refused 150200000"}) {
		t.Fatal(got)
	}
}

func TestClientsShareOneDailyBudget(t *testing.T) {
	t.Parallel()
	key := rawKey(t, 0x51)
	log := filepath.Join(t.TempDir(), "audit.json")
	const daily = "VECTOR_SIGNER_SPEND_LIMIT_DAILY=200000" // one payment fee
	clients := [2]*session{start(t, key, log, daily), start(t, key, log, daily)}
	tx := payment(key.address, 4_000_000)

	var answers [2]string
	var group sync.WaitGroup
	for i, s := range clients {
		group.Go(func() { answers[i], _ = s.answer("sign", map[string]any{"txCbor": tx}) })
	}
	group.Wait()
	slices.Sort(answers[:]) // "# Signed" sorts before "REFUSED".
	if !strings.HasPrefix(answers[0], "# Signed") || strings.Contains(answers[1], "```") ||
		!strings.HasPrefix(answers[1], "REFUSED. Net outflow 0.200000 AP3X exceeds the remaining daily budget") {
		t.Fatalf("want one signature and one refusal:\n%s\n%s", answers[0], answers[1])
	}
	if got := decisions(t, log); !slices.Equal(got, []string{"signed 200000", "refused 200000"}) {
		t.Fatal(got)
	}
	contains(t, clients[0].limits(), "Committed today: 0.200000 AP3X")
}

// A signature leaves the signer only after its audit entry is on disk.
func TestAuditFailures(t *testing.T) {
	t.Parallel()
	key := rawKey(t, 0x51)
	tx := payment(key.address, 4_000_000)
	const unverified = "REFUSED. Could not verify the daily budget. Check the audit log: "

	t.Run("unwritable log", func(t *testing.T) {
		t.Parallel()
		log := filepath.Join(t.TempDir(), "missing", "audit.json")
		s := start(t, key, log)
		answer := s.sign(tx)
		contains(t, answer, "REFUSED. A signature was produced but could not be durably recorded", "withheld")
		if strings.Contains(answer, "```") || strings.Contains(answer, hex.EncodeToString(ed25519.Sign(key.private, bodyHash(t, tx)))) {
			t.Fatalf("the signature left the signer:\n%s", answer)
		}
		// This process still counts it.
		contains(t, s.limits(), "Committed today: 0.200000 AP3X")
		contains(t, s.sign(payment(stranger, 150_000_000)),
			"REFUSED. Net outflow 150.200000 AP3X exceeds the per-transaction limit", "could NOT be recorded")
		contains(t, s.limits(), "Committed today: 0.200000 AP3X")
		absent(t, filepath.Dir(log))
	})

	t.Run("log that disappears", func(t *testing.T) {
		t.Parallel()
		log := filepath.Join(t.TempDir(), "audit.json")
		s := start(t, key, log)
		contains(t, s.sign(tx), "# Signed")
		if err := os.Rename(log, log+".saved"); err != nil {
			t.Fatal(err)
		}
		contains(t, s.sign(tx), unverified+log)
		contains(t, s.limits(), "Could not verify the daily budget")
		absent(t, log)
	})

	t.Run("corrupt log", func(t *testing.T) {
		t.Parallel()
		log := filepath.Join(t.TempDir(), "audit.json")
		if err := os.WriteFile(log, []byte("["), 0o600); err != nil {
			t.Fatal(err)
		}
		contains(t, start(t, key, log).sign(tx), unverified+log)
		if data, err := os.ReadFile(log); err != nil || string(data) != "[" {
			t.Fatalf("the corrupt log changed: %q %v", data, err)
		}
	})
}

// Each kind of refusal, and a real signature, with a key from a mnemonic. The
// harness checks every answer and stderr for the words and the private key.
func TestSecretsStayInside(t *testing.T) {
	t.Parallel()
	key := mnemonicKey(t)
	log := filepath.Join(t.TempDir(), "audit.json")
	s := start(t, key, log, "VECTOR_SIGNER_SPEND_LIMIT_DAILY=200000")
	// The derivation in this test agrees with the signer, so it looks for the right private key.
	contains(t, s.call("get_public_key", nil), "Public key (Ed25519, hex): "+hex.EncodeToString(key.public))
	contains(t, s.call("get_address", nil), key.text)
	tx := payment(key.address, 4_000_000)
	contains(t, s.preview(tx), "would be ALLOWED")
	contains(t, s.sign(tx), "# Signed")
	contains(t, s.sign(tx), "remaining daily budget")
	contains(t, s.sign(payment(stranger, 150_000_000)), "per-transaction limit")
	contains(t, s.sign("not-hex"), "could not be decoded")
	contains(t, s.preview("00"), "Could not decode")
	s.answer("sign", map[string]any{"txCbor": 1})
	contains(t, s.limits(), "Recent decisions:")
	if err := os.WriteFile(log, []byte("["), 0o600); err != nil {
		t.Fatal(err)
	}
	contains(t, s.sign(tx), "REFUSED. Could not verify")
	contains(t, s.preview(tx), "Could not check spend policy")
	contains(t, s.limits(), "Could not verify")
}

// Without input resolution a signature needs a bound on the loss.
func TestOfflineExposure(t *testing.T) {
	t.Parallel()
	key := rawKey(t, 0x51)
	s := start(t, key, filepath.Join(t.TempDir(), "audit.json"), "VECTOR_SIGNER_SPEND_LIMIT_PER_TX=5000000")
	spend := func(extra map[uint64]any) string {
		body := map[uint64]any{13: inputSet(utxo{0x0c, 2}), 16: to(key.address, 495_000_000)}
		for field, value := range extra {
			body[field] = value
		}
		return transaction([]utxo{{0x0a, 0}}, []output{to(key.address, 5_000_000)}, 200_000, body)
	}
	contains(t, s.preview(spend(nil)), "Net outflow: unknown")
	contains(t, s.sign(spend(nil)), "REFUSED. Collateral exposure")
	// 17 is the total collateral, 22 the treasury donation.
	over := spend(map[uint64]any{17: 5_000_000, 22: 4_800_001})
	contains(t, s.preview(over), "Treasury donation: 4.800001 AP3X")
	contains(t, s.sign(over), "REFUSED. Net outflow 5.000001 AP3X exceeds the per-transaction limit")
	contains(t, s.sign(spend(map[uint64]any{17: 5_000_000, 22: 4_800_000})), "# Signed")
	contains(t, s.limits(), "Committed today: 5.000000 AP3X")
}

func TestInputResolution(t *testing.T) {
	t.Parallel()
	key, other := rawKey(t, 0x51), rawKey(t, 0x52)
	own, theirs, big := utxo{0x0a, 0}, utxo{0x0b, 1}, utxo{0x0c, 2}

	type unspent struct {
		address  string
		lovelace uint64
	}
	reference := func(id string, index uint64) string { return fmt.Sprintf("%s#%d", id, index) }
	ledger := map[string]unspent{
		reference(hex.EncodeToString(own.hash()), own.index):       {key.text, 10_000_000},
		reference(hex.EncodeToString(theirs.hash()), theirs.index): {other.text, 500_000_000},
		reference(hex.EncodeToString(big.hash()), big.index):       {key.text, 500_000_000},
	}
	var mu sync.Mutex
	var requests [][]byte
	ogmios := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, body)
		mu.Unlock()
		var request struct {
			Params struct {
				OutputReferences []struct {
					Transaction struct{ ID string }
					Index       uint64
				}
			}
		}
		_ = json.Unmarshal(body, &request)
		result := []any{}
		for _, ref := range request.Params.OutputReferences {
			if found, ok := ledger[reference(ref.Transaction.ID, ref.Index)]; ok {
				result = append(result, map[string]any{
					"transaction": map[string]any{"id": ref.Transaction.ID}, "index": ref.Index,
					"address": found.address, "value": map[string]any{"ada": map[string]any{"lovelace": found.lovelace}},
				})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "method": "queryLedgerState/utxo", "result": result, "id": nil})
	}))
	t.Cleanup(ogmios.Close)
	// It accepts a connection and closes it without an answer.
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	t.Cleanup(dead.Close)

	// The path and the query of an endpoint can hold a token.
	secretive := key
	secretive.secrets = slices.Concat(key.secrets, []string{"path-token", "query-token"})
	signer := func(endpoint string, env ...string) *session {
		return start(t, secretive, filepath.Join(t.TempDir(), "audit.json"),
			append(env, "VECTOR_SIGNER_OGMIOS_URL="+endpoint+"/path-token?key=query-token")...)
	}
	// The other party funds 500 AP3X and pays a stranger 300. The signer puts in 10 and takes 10 back.
	multiParty := transaction([]utxo{own, theirs},
		[]output{to(stranger, 300_000_000), to(other.address, 199_800_000), to(key.address, 10_000_000)}, 200_000, nil)

	resolving := signer(ogmios.URL)
	items := parts(t, multiParty)
	theirWitness := []any{other.public, ed25519.Sign(other.private, bodyHash(t, multiParty))}
	partly := hex.EncodeToString(slices.Concat([]byte{0x84}, items[0], encode(map[uint64]any{0: []any{theirWitness}}), items[2], items[3]))
	answer := resolving.sign(partly)
	contains(t, answer, "# Signed", "Net outflow: 0.200000 AP3X (counted from this signer's own inputs")
	witnesses := vkeys(t, signedCBOR(t, answer))
	if len(witnesses) != 2 || !bytes.Equal(witnesses[0], encode(theirWitness)) || !verified(witnesses[1], key.public, bodyHash(t, multiParty)) {
		t.Fatalf("want the other witness, then this one:\n%s", answer)
	}
	// One query left the signer. It names the output references and nothing else.
	var query, want any
	expected := fmt.Sprintf(`{"jsonrpc":"2.0","method":"queryLedgerState/utxo","params":{"outputReferences":[{"transaction":{"id":"%x"},"index":0},{"transaction":{"id":"%x"},"index":1}]},"id":null}`, own.hash(), theirs.hash())
	mu.Lock()
	sent := slices.Clone(requests)
	mu.Unlock()
	if len(sent) != 1 || json.Unmarshal(sent[0], &query) != nil || json.Unmarshal([]byte(expected), &want) != nil || !reflect.DeepEqual(query, want) {
		t.Fatalf("queries: %q", sent)
	}
	contains(t, resolving.sign(transaction([]utxo{big}, []output{to(stranger, 499_800_000)}, 200_000, nil)),
		"REFUSED. Net outflow 500.000000 AP3X exceeds the per-transaction limit")

	toSelf := transaction([]utxo{own}, []output{to(key.address, 9_800_000)}, 200_000, nil)
	strict := signer(dead.URL)
	contains(t, strict.preview(toSelf), "would be REFUSED - Input resolution is required")
	contains(t, strict.sign(toSelf), "REFUSED. Input resolution is required")
	contains(t, strict.limits(), "Committed today: 0.000000 AP3X")

	lenient := signer(dead.URL, "VECTOR_SIGNER_ALLOW_FALLBACK=true")
	contains(t, lenient.sign(toSelf), "# Signed", "fallback rule")
	contains(t, lenient.sign(multiParty), "REFUSED. Net outflow 500.000000 AP3X",
		"(fallback rule), because input resolution failed (Ogmios could not be reached (network error or timeout))")
}
