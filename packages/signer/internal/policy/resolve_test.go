package policy

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/tx"
	"github.com/btcsuite/btcd/btcutil/bech32"
)

func TestResolveUsesPaymentNotStake(t *testing.T) {
	spend := tx.Input{Hash: strings.Repeat("ab", 32), Index: 1}
	script := tx.Input{Hash: strings.Repeat("cd", 32), Index: 2}
	own := testAddress(t, 0x61, nil)
	otherStake := testAddress(t, 0x01, bytes.Repeat([]byte{0xbb}, 28))
	scriptAddress := testAddress(t, 0x71, nil)
	result := rpcResult(utxoRow(strings.ToUpper(spend.Hash), spend.Index, otherStake, "9.0"),
		utxoRow(script.Hash, script.Index, scriptAddress, "80"))
	var want any
	_ = json.Unmarshal([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","method":"queryLedgerState/utxo","params":{"outputReferences":[{"transaction":{"id":%q},"index":1},{"transaction":{"id":%q},"index":2}]},"id":null}`, spend.Hash, script.Hash)), &want)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got any
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil || r.Method != http.MethodPost || !reflect.DeepEqual(got, want) {
			t.Error("Ogmios must receive only the distinct output references")
			http.Error(w, "invalid query", http.StatusBadRequest)
			return
		}
		_, _ = w.Write(result)
	}))
	defer server.Close()

	transaction := tx.Transaction{
		Fee:              2,
		Inputs:           []tx.Input{spend, script},
		Collateral:       []tx.Input{spend},
		Outputs:          []tx.Output{{Address: own, Lovelace: 5}, {Address: scriptAddress, Lovelace: 82}},
		CollateralReturn: &tx.Output{Address: own, Lovelace: 6},
	}
	resolver, err := NewResolver(server.URL, "", false)
	if err != nil {
		t.Fatal(err)
	}
	resolved := resolver.Resolve(context.Background(), &transaction)
	limit := big.NewInt(4)
	d := Evaluate(&transaction, own, strings.Repeat("a1", 28), Limits{PerTx: limit, Daily: limit}, new(big.Int), resolved)
	if d.Rule != "own-inputs" || d.Outflow.Cmp(limit) != 0 || d.Reason != "" {
		t.Fatalf("unexpected decision: %+v", d)
	}
}

func TestReadOutputsRejectsUnsafeResponses(t *testing.T) {
	input := tx.Input{Hash: strings.Repeat("ab", 32), Index: 1}
	wanted := map[tx.Input]struct{}{input: {}}
	pointer := testAddress(t, 0x41, []byte{0x81, 0, 0, 1})
	row := utxoRow(input.Hash, input.Index, pointer, "42")
	outputs, err := readOutputs(rpcResult(row), wanted)
	if err != nil || outputs[input] != (resolvedOutput{paymentKeyHash: strings.Repeat("a1", 28), lovelace: 42}) {
		t.Fatalf("valid pointer lookup failed: %v, %v", outputs, err)
	}
	for _, test := range []struct {
		name string
		rows []string
	}{
		{"duplicate reference", []string{row, row}},
		{"reference not requested", []string{row, utxoRow(strings.Repeat("de", 32), input.Index, pointer, "1")}},
		{"out of safe integer range", []string{utxoRow(input.Hash, input.Index, pointer, "9007199254740992")}},
		{"fraction rounded to a whole number", []string{utxoRow(input.Hash, input.Index, pointer, "9007199254740991.1")}},
		{"ambiguous amount field", []string{utxoRow(input.Hash, input.Index, pointer, `42,"lovelace":9`)}},
		{"truncated pointer payload", []string{utxoRow(input.Hash, input.Index, testAddress(t, 0x41, []byte{0x81, 0, 0}), "42")}},
		{"reward address in payment HRP", []string{utxoRow(input.Hash, input.Index, testAddress(t, 0xe1, nil), "42")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := readOutputs(rpcResult(test.rows...), wanted); err == nil {
				t.Fatal("accepted an unsafe resolution")
			}
		})
	}
}

func TestResolveDoesNotFollowRedirects(t *testing.T) {
	const token = "private-test-token"
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/rpc" {
					t.Error("followed a redirect")
					return
				}
				w.Header().Set("Location", "/elsewhere?token="+token)
				w.WriteHeader(status)
				_, _ = io.WriteString(w, r.RequestURI)
			}))
			defer server.Close()

			resolver, err := NewResolver(server.URL+"/rpc?token="+token, "", false)
			if err != nil {
				t.Fatal(err)
			}
			tr := tx.Transaction{Inputs: []tx.Input{{Hash: strings.Repeat("ab", 32)}}}
			resolution := resolver.Resolve(context.Background(), &tr)
			if resolution.resolved || !strings.Contains(resolution.why, fmt.Sprintf("HTTP %d", status)) ||
				strings.Contains(resolution.why, token) || strings.Contains(resolution.why, server.URL) {
				t.Fatalf("unsafe redirect result: %+v", resolution)
			}
		})
	}
}

func TestNewResolverValidatesURL(t *testing.T) {
	const token = "private-test-token"
	for _, test := range []struct {
		name, endpoint, description string
	}{
		{"default port", "https://example.test/rpc?token=" + token, "on (Ogmios at example.test)"},
		{"minimum port", "http://localhost:1", "on (Ogmios at localhost:1)"},
		{"maximum port and IPv6", "https://[2001:db8::1]:65535/rpc%23v6?token=" + token, "on (Ogmios at [2001:db8::1]:65535)"},
		{"wrong scheme", "ftp://example.test/?token=" + token, ""},
		{"missing host", "https://:443", ""},
		{"credentials", "https://user:" + token + "@example.test", ""},
		{"empty credentials", "https://@example.test", ""},
		{"unbracketed IPv6", "http://2001:db8::1", ""},
		{"missing IPv6 bracket", "http://[2001:db8::1", ""},
		{"extra IPv6 bracket", "http://[2001:db8::1]]", ""},
		{"bracketed name", "http://[example.test]", ""},
		{"bracketed IPv4", "http://[127.0.0.1]", ""},
		{"non-numeric port", "http://example.test:abc", ""},
		{"empty port", "https://example.test:", ""},
		{"empty IPv6 port", "https://[::1]:", ""},
		{"port zero", "https://example.test:0", ""},
		{"port overflow", "http://example.test:65536", ""},
		{"fragment", "http://example.test/#" + token, ""},
		{"empty fragment", "http://example.test/#", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			resolver, err := NewResolver(test.endpoint, "", false)
			if test.description != "" {
				if err != nil || resolver.Description() != test.description {
					t.Fatalf("description = %q, error = %v; want %q", resolver.Description(), err, test.description)
				}
			} else if resolver != nil || err == nil || strings.Contains(err.Error(), token) ||
				strings.Contains(err.Error(), test.endpoint) {
				t.Fatalf("expected a redacted startup error, got %v", err)
			}
		})
	}

	resolver, err := NewResolver(" \t ", filepath.Join(t.TempDir(), "missing-ca.pem"), true)
	if err != nil || resolver != nil || resolver.Description() != "off (VECTOR_SIGNER_OGMIOS_URL is not set)" {
		t.Fatalf("blank endpoint did not disable the resolver: %v", err)
	}
	if result := resolver.Resolve(context.Background(), nil); result.resolved || result.outputs != nil || result.why != "" {
		t.Fatalf("unexpected disabled resolution: %+v", result)
	}
}

func TestResolverTLSRoots(t *testing.T) {
	input := tx.Input{Hash: strings.Repeat("ab", 32)}
	tr := tx.Transaction{Inputs: []tx.Input{input}}
	answer := rpcResult(utxoRow(input.Hash, input.Index, testAddress(t, 0x61, nil), "42"))
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(answer)
	}))
	defer server.Close()
	const token = "private-test-token"
	endpoint := server.URL + "/rpc?token=" + token
	direct, err := NewResolver(endpoint, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if result := direct.Resolve(context.Background(), &tr); result.resolved || result.why == "" ||
		strings.Contains(result.why, token) || strings.Contains(result.why, server.URL) {
		t.Fatalf("expected a redacted error for an untrusted certificate: %+v", result)
	}

	dir := t.TempDir()
	caFile := filepath.Join(dir, "trusted.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	bundle := bytes.Join([][]byte{[]byte("# private authorities\r\n"), cert, []byte("\n  # local CA"), cert, []byte("# end")}, []byte("\n"))
	if err := os.WriteFile(caFile, bundle, 0o600); err != nil {
		t.Fatal(err)
	}
	trusted, err := NewResolver(endpoint, caFile, false)
	if err != nil {
		t.Fatal(err)
	}
	if result := trusted.Resolve(context.Background(), &tr); !result.resolved || result.outputs[input].lovelace != 42 {
		t.Fatalf("a trusted resolution failed: %+v", result)
	}

	badFile := filepath.Join(dir, token+".pem")
	badCert := append([]byte("-----BEGIN CERTIFICATE-----\n"+token+"\n-----END CERTIFICATE-----\n"), cert...)
	if err := os.WriteFile(badFile, badCert, 0o600); err != nil {
		t.Fatal(err)
	}
	emptyFile := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(emptyFile, []byte("# no certificates\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{badFile, emptyFile, filepath.Join(dir, token+"-missing.pem")} {
		if resolver, err := NewResolver(endpoint, path, false); resolver != nil || err == nil ||
			!strings.Contains(err.Error(), "NODE_EXTRA_CA_CERTS") || strings.Contains(err.Error(), token) {
			t.Fatalf("expected a redacted CA file error, got %v", err)
		}
	}
}

func TestResolverUsesEnvironmentProxyOnlyOnRequest(t *testing.T) {
	// ProxyFromEnvironment caches its first environment. Use a fresh process.
	const child = "VECTOR_SIGNER_RESOLVER_PROXY_TEST_CHILD"
	if os.Getenv(child) != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestResolverUsesEnvironmentProxyOnlyOnRequest$")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("proxy test failed: %v\n%s", err, out)
		}
		return
	}

	const host = "ogmios.example"
	input := tx.Input{Hash: strings.Repeat("ab", 32)}
	tr := tx.Transaction{Inputs: []tx.Input{input}}
	addr := testAddress(t, 0x61, nil)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(rpcResult(utxoRow(input.Hash, input.Index, addr, "7")))
	}))
	defer origin.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != host || r.Method != http.MethodPost {
			t.Error("the proxy did not receive the Ogmios POST")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write(rpcResult(utxoRow(input.Hash, input.Index, addr, "8")))
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	t.Setenv("REQUEST_METHOD", "")

	for _, test := range []struct {
		name     string
		useProxy bool
		lovelace uint64
	}{{"direct", false, 7}, {"proxy", true, 8}} {
		t.Run(test.name, func(t *testing.T) {
			resolver, err := NewResolver("http://"+host, "", test.useProxy)
			if err != nil {
				t.Fatal(err)
			}
			// Use a non-loopback URL so net/http does not bypass the proxy.
			// Dial only the test servers. Do not use public DNS.
			resolver.client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				switch address {
				case host + ":80":
					address = origin.Listener.Addr().String()
				case proxy.Listener.Addr().String():
				default:
					return nil, fmt.Errorf("unexpected dial address %q", address)
				}
				return (&net.Dialer{}).DialContext(ctx, network, address)
			}
			if result := resolver.Resolve(context.Background(), &tr); !result.resolved || result.outputs[input].lovelace != test.lovelace {
				t.Fatalf("the request reached the wrong server: %+v", result)
			}
		})
	}
}

func TestReadAnswerCapsStream(t *testing.T) {
	body := bytes.Repeat([]byte{' '}, maxAnswerBytes+1)
	copy(body, rpcResult())
	res := &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Body: io.NopCloser(bytes.NewReader(body))}
	if _, err := readAnswer(res); err == nil || !strings.Contains(err.Error(), "over 4194304 bytes") {
		t.Fatalf("oversize stream: %v", err)
	}
}

func testAddress(t *testing.T, header byte, stake []byte) string {
	t.Helper()
	payload := append([]byte{header}, bytes.Repeat([]byte{0xa1}, 28)...)
	address, err := bech32.EncodeFromBase256("addr", append(payload, stake...))
	if err != nil {
		t.Fatal(err)
	}
	return address
}

func rpcResult(rows ...string) []byte {
	return []byte(`{"jsonrpc":"2.0","method":"queryLedgerState/utxo","id":null,"result":[` + strings.Join(rows, ",") + `]}`)
}

func utxoRow(hash string, index uint64, address, lovelace string) string {
	return fmt.Sprintf(`{"transaction":{"id":%q},"index":%d,"address":%q,"value":{"ada":{"lovelace":%s}}}`, hash, index, address, lovelace)
}
