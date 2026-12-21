package policy

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/address"
	"github.com/Apex-Fusion/mcp-server/packages/signer/internal/tx"
)

const (
	utxoMethod     = "queryLedgerState/utxo"
	maxAnswerBytes = 4 * 1024 * 1024
)

type Resolution struct {
	resolved bool
	outputs  map[tx.Input]resolvedOutput
	why      string
}

type resolvedOutput struct {
	paymentKeyHash string // Empty for a script payment credential.
	lovelace       uint64
}

// Resolver queries one configured Ogmios endpoint for spent outputs.
type Resolver struct {
	endpoint *url.URL
	client   http.Client
}

// NewResolver checks the configuration before the signer accepts requests.
// A blank endpoint disables input resolution.
func NewResolver(endpoint, extraCAFile string, useProxy bool) (*Resolver, error) {
	endpoint = strings.TrimSpace(endpoint)
	if endpoint == "" {
		return nil, nil
	}
	u, err := url.Parse(endpoint)
	// Reject even an empty fragment. The HTTP request would silently omit it.
	if err != nil || strings.Contains(endpoint, "#") || !validOgmiosURL(u) {
		return nil, errors.New("invalid VECTOR_SIGNER_OGMIOS_URL: expected an http:// or https:// URL without credentials or a fragment")
	}

	var tlsConfig *tls.Config
	if extraCAFile != "" {
		roots, err := loadExtraRoots(extraCAFile)
		if err != nil {
			return nil, err
		}
		tlsConfig = &tls.Config{RootCAs: roots}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if useProxy {
		transport.Proxy = http.ProxyFromEnvironment
	}
	transport.TLSClientConfig = tlsConfig
	return &Resolver{endpoint: u, client: http.Client{
		Transport: transport,
		Timeout:   10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}, nil
}

func validOgmiosURL(u *url.URL) bool {
	host := u.Hostname()
	if (u.Scheme != "http" && u.Scheme != "https") || u.User != nil ||
		host == "" || strings.HasSuffix(u.Host, ":") || strings.ContainsAny(host, "[]") {
		return false
	}
	if strings.HasPrefix(u.Host, "[") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.Is6() {
			return false
		}
	} else if strings.ContainsAny(host, `:<>"`) {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		return err == nil && n != 0
	}
	return true
}

func loadExtraRoots(path string) (*x509.CertPool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.New("invalid NODE_EXTRA_CA_CERTS: could not read the certificate file")
	}
	const invalidPEM = "invalid NODE_EXTRA_CA_CERTS: expected a file of PEM certificates"
	var loaded bool
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, errors.New("NODE_EXTRA_CA_CERTS: could not load the system certificate roots")
	}
	for data = bytes.TrimSpace(data); len(data) != 0; data = bytes.TrimSpace(data) {
		// Allow comments outside the certificate blocks. Do not let
		// pem.Decode silently skip a malformed block before a valid one.
		if data[0] == '#' {
			_, data, _ = bytes.Cut(data, []byte("\n"))
			continue
		}
		if !bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) {
			return nil, errors.New(invalidPEM)
		}
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 ||
			bytes.Contains(data[:len(data)-len(rest)], []byte("\n-----BEGIN ")) {
			return nil, errors.New(invalidPEM)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errors.New(invalidPEM)
		}
		roots.AddCert(cert)
		loaded = true
		data = rest
	}
	if !loaded {
		return nil, errors.New(invalidPEM)
	}
	return roots, nil
}

// Description reports only the endpoint host. Its path and query can contain secrets.
func (r *Resolver) Description() string {
	if r == nil {
		return "off (VECTOR_SIGNER_OGMIOS_URL is not set)"
	}
	return "on (Ogmios at " + r.endpoint.Host + ")"
}

// Resolve looks up each spending and collateral input without sending the transaction.
func (r *Resolver) Resolve(ctx context.Context, t *tx.Transaction) Resolution {
	if r == nil {
		return Resolution{}
	}
	if len(t.Inputs) == 0 && len(t.Collateral) == 0 {
		return Resolution{resolved: true}
	}
	outputs, err := r.queryOgmios(ctx, t.Inputs, t.Collateral)
	if err != nil {
		return Resolution{why: "input resolution failed (" + err.Error() + ")"}
	}
	return Resolution{resolved: true, outputs: outputs}
}

// queryOgmios can see output references only, not the rest of the transaction.
func (r *Resolver) queryOgmios(ctx context.Context, groups ...[]tx.Input) (map[tx.Input]resolvedOutput, error) {
	type transactionID struct {
		ID string `json:"id"`
	}
	type reference struct {
		Transaction transactionID `json:"transaction"`
		Index       uint64        `json:"index"`
	}
	type params struct {
		OutputReferences []reference `json:"outputReferences"`
	}
	var count int
	for _, group := range groups {
		count += len(group)
	}
	wanted := make(map[tx.Input]struct{}, count)
	refs := make([]reference, 0, count)
	for _, group := range groups {
		for _, input := range group {
			if _, ok := wanted[input]; ok {
				continue
			}
			wanted[input] = struct{}{}
			refs = append(refs, reference{transactionID{input.Hash}, input.Index})
		}
	}
	body, _ := json.Marshal(struct {
		Version string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  params `json:"params"`
		ID      any    `json:"id"`
	}{"2.0", utxoMethod, params{refs}, nil})

	const unreachable = "Ogmios could not be reached (network error or timeout)"
	req := &http.Request{
		Method: http.MethodPost,
		URL:    r.endpoint,
		Header: http.Header{
			"Accept":       {"application/json"},
			"Content-Type": {"application/json"},
		},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
	}
	res, err := r.client.Do(req.WithContext(ctx))
	if err != nil {
		return nil, errors.New(unreachable)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return nil, fmt.Errorf("Ogmios answered HTTP %d", res.StatusCode)
	}
	answer, err := readAnswer(res)
	if err != nil {
		return nil, err
	}
	return readOutputs(answer, wanted)
}

func readAnswer(res *http.Response) ([]byte, error) {
	if res.ContentLength > maxAnswerBytes {
		return nil, fmt.Errorf("the Ogmios answer is over %d bytes", maxAnswerBytes)
	}
	if res.StatusCode == http.StatusNoContent || res.StatusCode == http.StatusResetContent {
		return nil, errors.New("the Ogmios answer has no body")
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxAnswerBytes+1))
	if err != nil {
		return nil, errors.New("the Ogmios answer could not be read in full (network error or timeout)")
	}
	if len(body) > maxAnswerBytes {
		return nil, fmt.Errorf("the Ogmios answer is over %d bytes", maxAnswerBytes)
	}
	// TextDecoder strips a leading UTF-8 BOM before the original JSON parse.
	body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))
	if !utf8.Valid(body) || !json.Valid(body) {
		return nil, errors.New("the Ogmios answer is not JSON")
	}
	return body, nil
}

func readOutputs(answer []byte, wanted map[tx.Input]struct{}) (map[tx.Input]resolvedOutput, error) {
	envelope, ok := objectFields(answer)
	if !ok {
		return nil, errors.New("the Ogmios answer is not a JSON-RPC response")
	}
	if errorValue, ok := envelope["error"]; ok {
		fields, _ := objectFields(errorValue)
		if code, err := strconv.ParseInt(string(fields["code"]), 10, 32); err == nil {
			return nil, fmt.Errorf("Ogmios answered with JSON-RPC error %d", code)
		}
		return nil, errors.New("Ogmios answered with JSON-RPC error")
	}
	result := envelope["result"]
	if len(result) == 0 || result[0] != '[' {
		return nil, errors.New("the Ogmios answer holds no list of outputs")
	}
	if jsonString(envelope["jsonrpc"]) != "2.0" || !bytes.Equal(envelope["id"], []byte("null")) {
		return nil, errors.New("the Ogmios answer is not a JSON-RPC response")
	}
	if method, ok := envelope["method"]; ok && jsonString(method) != utxoMethod {
		return nil, errors.New("the Ogmios answer is not a JSON-RPC response")
	}

	outputs := make(map[tx.Input]resolvedOutput, len(wanted))
	dec := json.NewDecoder(bytes.NewReader(result))
	_, _ = dec.Token() // The result is a validated JSON array.
	var row json.RawMessage
	for dec.More() {
		if err := dec.Decode(&row); err != nil {
			return nil, errors.New("the Ogmios answer is not JSON")
		}
		fields, _ := objectFields(row)
		transaction, _ := objectFields(fields["transaction"])
		hash := jsonString(transaction["id"])
		index, isIndex := safeWhole(fields["index"])
		var hashBytes [32]byte
		if len(hash) != hex.EncodedLen(len(hashBytes)) || !isIndex {
			return nil, errors.New("the Ogmios answer holds an output without a valid output reference")
		}
		if _, err := hex.Decode(hashBytes[:], []byte(hash)); err != nil {
			return nil, errors.New("the Ogmios answer holds an output without a valid output reference")
		}
		ref := tx.Input{Hash: strings.ToLower(hash), Index: index}
		if _, ok := wanted[ref]; !ok {
			return nil, fmt.Errorf("the Ogmios answer holds output %s, which was not asked for", refName(ref))
		}
		if _, ok := outputs[ref]; ok {
			return nil, fmt.Errorf("the Ogmios answer holds output %s twice", refName(ref))
		}
		value, _ := objectFields(fields["value"])
		ada, _ := objectFields(value["ada"])
		lovelace, ok := safeWhole(ada["lovelace"])
		if !ok {
			return nil, fmt.Errorf("the Ogmios answer gives output %s a lovelace amount that is not a safe whole number", refName(ref))
		}
		keyHash, ok := address.PaymentKeyHash(jsonString(fields["address"]))
		if !ok {
			return nil, fmt.Errorf("the Ogmios answer gives output %s an address that is not bech32", refName(ref))
		}
		outputs[ref] = resolvedOutput{paymentKeyHash: keyHash, lovelace: lovelace}
	}
	return outputs, nil
}

// objectFields reads an object from validated JSON without accepting duplicate names.
func objectFields(raw []byte) (map[string]json.RawMessage, bool) {
	raw = bytes.TrimLeft(raw, " \t\r\n")
	if len(raw) == 0 || raw[0] != '{' {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	_, _ = dec.Token()
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		name, ok := token.(string)
		if err != nil || !ok {
			return nil, false
		}
		if _, ok := fields[name]; ok {
			return nil, false
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, false
		}
		fields[name] = value
	}
	return fields, true
}

func jsonString(raw []byte) string {
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}

func safeWhole(raw []byte) (uint64, bool) {
	if value, err := strconv.ParseUint(string(raw), 10, 53); err == nil {
		return value, true
	}
	// Keep integral decimals and exponent notation without rounding or unbounded powers.
	if len(raw) == 0 || len(raw) > 64 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return 0, false
	}
	if i := bytes.IndexAny(raw, "eE"); i >= 0 {
		if _, err := strconv.ParseInt(string(raw[i+1:]), 10, 8); err != nil {
			return 0, false
		}
	}
	var value big.Rat
	if _, ok := value.SetString(string(raw)); !ok || value.Sign() < 0 || !value.IsInt() || value.Num().BitLen() > 53 {
		return 0, false
	}
	return value.Num().Uint64(), true
}
