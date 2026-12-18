package jury

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
	"github.com/fxamacker/cbor/v2"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

var documentCBOR = func() cbor.DecMode {
	mode, err := (cbor.DecOptions{MaxNestedLevels: 64}).DecMode()
	if err != nil {
		panic(err)
	}
	return mode
}()

type fetchedDocument struct {
	uri, source, hash      string
	txHash, typ, mediaType *string
	bytes                  []byte
	warnings               []string
}

func readDocument(ctx context.Context, c *provider.Client, uri string) (fetchedDocument, error) {
	uri = strings.TrimSpace(uri)
	txHash, err := txHashOfURI(uri)
	if err != nil {
		return fetchedDocument{}, err
	}
	doc := fetchedDocument{uri: uri, warnings: []string{}}
	if txHash != "" {
		metadata, err := transactionDocument(ctx, c, txHash)
		if err != nil {
			return fetchedDocument{}, err
		}
		doc.source, doc.txHash, doc.typ, doc.mediaType = "metadata", &txHash, &metadata.typ, &metadata.mediaType
		doc.bytes = metadata.bytes
	} else {
		if !strings.HasPrefix(uri, "https://") {
			return fetchedDocument{}, fmt.Errorf("%.80q is not a vector-tx: or https:// URI; this reader reads only those.", uri)
		}
		status, mediaType, raw, err := outbound.DoWithContentType(ctx, http.MethodGet, uri, documentHeaders("*/*"), nil, maxDocumentFetchBytes, 20*time.Second)
		if err != nil {
			return fetchedDocument{}, err
		}
		if status != http.StatusOK {
			return fetchedDocument{}, fmt.Errorf("The document host answered HTTP %d.", status)
		}
		raw = fetchDocumentUTF8(raw)
		if bytes.Contains(raw, []byte("\ufffd")) {
			doc.warnings = append(doc.warnings, "the body holds U+FFFD: if the document is not UTF-8, its hash differs from the hash of the bytes on the host")
		}
		doc.source, doc.bytes = "https", raw
		if mediaType != "" {
			doc.mediaType = &mediaType
		}
	}
	doc.hash = documentHash(doc.bytes)
	return doc, nil
}

// Hash the UTF-8 text returned by safeFetch in TS. Replace each maximal
// prefix of an invalid sequence once, just as Buffer.toString("utf8") does.
func fetchDocumentUTF8(raw []byte) []byte {
	if utf8.Valid(raw) {
		return raw
	}
	text := make([]byte, 0, len(raw))
	start := 0
	for i := 0; i < len(raw); {
		r, width := utf8.DecodeRune(raw[i:])
		if r != utf8.RuneError || width != 1 {
			i += width
			continue
		}
		text = utf8.AppendRune(append(text, raw[start:i]...), utf8.RuneError)
		// FullRune reports false only for a valid, incomplete prefix.
		for i+width < len(raw) && !utf8.FullRune(raw[i:i+width+1]) {
			width++
		}
		i += width
		start = i
	}
	return append(text, raw[start:]...)
}

func documentHeaders(accept string) http.Header {
	return http.Header{"Accept": {accept}, "User-Agent": {"vector-mcp-builder"}}
}

type koiosDocumentRow struct {
	TxHash   string          `json:"tx_hash"`
	Metadata json.RawMessage `json:"metadata"`
	CBOR     string          `json:"cbor"`
}

func findKoiosDocumentRow(ctx context.Context, c *provider.Client, route, txHash string) (*koiosDocumentRow, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var rows []json.RawMessage
	if err := c.Koios(ctx, route, map[string][]string{"_tx_hashes": {txHash}}, &rows); err != nil {
		return nil, err
	}
	for _, item := range rows {
		var row koiosDocumentRow
		if json.Unmarshal(item, &row) == nil && strings.EqualFold(row.TxHash, txHash) {
			return &row, nil
		}
	}
	return nil, nil
}

func transactionDocument(ctx context.Context, c *provider.Client, txHash string) (metadataDocument, error) {
	row, err := findKoiosDocumentRow(ctx, c, "tx_metadata", txHash)
	if err != nil {
		return metadataDocument{}, err
	}
	if row == nil {
		return metadataDocument{}, fmt.Errorf("Koios does not know the transaction %s: it is not confirmed yet, or it does not exist.", txHash)
	}
	var labels map[string]json.RawMessage
	_ = json.Unmarshal(row.Metadata, &labels) // Non-object metadata gives no JSON for the label.
	if label := labels["22084"]; len(label) != 0 && !bytes.Equal(label, []byte("null")) {
		dec := json.NewDecoder(bytes.NewReader(label))
		dec.UseNumber()
		var value any
		if err := dec.Decode(&value); err != nil {
			return metadataDocument{}, err
		}
		return documentFromMetadata(value)
	}

	label, err := documentLabelFromCBOR(ctx, c, txHash)
	if err != nil {
		return metadataDocument{}, err
	}
	if label == nil {
		return metadataDocument{}, fmt.Errorf("The transaction %s has no label %d metadata, so it carries no document.", txHash, documentLabel)
	}
	return metadatumDocument(label, txHash)
}

func documentLabelFromCBOR(ctx context.Context, c *provider.Client, txHash string) (common.TransactionMetadatum, error) {
	row, koiosErr := findKoiosDocumentRow(ctx, c, "tx_cbor", txHash)
	if koiosErr == nil {
		if row != nil && row.CBOR != "" {
			return documentLabelOfTx(row.CBOR, txHash)
		}
		koiosErr = errors.New("Koios keeps no CBOR of the transaction")
	}
	encoded, blockfrostErr := blockfrostDocumentCBOR(ctx, txHash)
	if blockfrostErr != nil {
		return nil, fmt.Errorf("Koios gives no JSON for the label %d metadata of the transaction %s, and its CBOR form cannot be read (%v; %v). Retry later: the transaction may carry a document that the indexers do not give now.", documentLabel, txHash, koiosErr, blockfrostErr)
	}
	if encoded == "" {
		return nil, nil
	}
	return documentLabelOfMetadatum(encoded, txHash)
}

func blockfrostDocumentCBOR(ctx context.Context, txHash string) (string, error) {
	base := os.Getenv("VECTOR_BLOCKFROST_URL")
	if base == "" {
		base = defaultBlockfrostURL
	}
	endpoint := strings.TrimRight(base, "/") + "/txs/" + txHash + "/metadata/cbor"
	status, raw, err := outbound.Do(ctx, http.MethodGet, endpoint, documentHeaders("application/json"), nil, maxDocumentFetchBytes, 15*time.Second)
	if err != nil {
		return "", errors.New("Blockfrost could not be read (network error, timeout or a refused answer)")
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("Blockfrost answered %d", status)
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil || rows == nil {
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			return "", errors.New("Blockfrost answered something that is not JSON")
		}
		return "", errors.New("Blockfrost answered something that is not a list")
	}
	for _, item := range rows {
		var row struct {
			Label    json.RawMessage `json:"label"`
			Metadata json.RawMessage `json:"metadata"`
			CBOR     json.RawMessage `json:"cbor_metadata"`
		}
		if json.Unmarshal(item, &row) != nil {
			continue
		}
		var label any
		if json.Unmarshal(row.Label, &label) != nil || (label != "22084" && label != float64(documentLabel)) {
			continue
		}
		for _, field := range []json.RawMessage{row.Metadata, row.CBOR} {
			var value string
			if json.Unmarshal(field, &value) == nil && value != "" {
				// A bare \\x is not a missing label. Leave it for the hex check.
				return value, nil
			}
		}
		return "", fmt.Errorf("Blockfrost lists the label %d without its CBOR", documentLabel)
	}
	return "", nil
}

func documentLabelOfTx(encoded, txHash string) (common.TransactionMetadatum, error) {
	tx, err := decodeDocumentTx(encoded)
	if err != nil {
		return nil, fmt.Errorf("The CBOR of the transaction %s does not decode (%v).", txHash, err)
	}
	return findDocumentLabel(tx.Metadata()), nil
}

func decodeDocumentTx(encoded string) (*conway.ConwayTransaction, error) {
	if len(encoded) > 2*maxDocumentFetchBytes {
		return nil, errors.New("The transaction exceeds the document read limit")
	}
	raw, err := hex.DecodeString(encoded)
	if err != nil {
		return nil, err
	}
	if err := documentCBOR.Wellformed(raw); err != nil {
		return nil, err
	}
	return conway.NewConwayTransactionFromCbor(raw)
}

func documentLabelOfMetadatum(encoded, txHash string) (common.TransactionMetadatum, error) {
	raw, err := hex.DecodeString(strings.TrimPrefix(encoded, `\x`))
	if err != nil || len(raw) == 0 {
		return nil, fmt.Errorf("The CBOR metadata of the transaction %s is not hex.", txHash)
	}
	if err := documentCBOR.Wellformed(raw); err != nil {
		return nil, fmt.Errorf("The CBOR metadata of the transaction %s does not decode (%v).", txHash, err)
	}
	metadata, err := common.DecodeMetadatumRaw(raw)
	if err != nil {
		return nil, fmt.Errorf("The CBOR metadata of the transaction %s does not decode (%v).", txHash, err)
	}
	if labelled := findDocumentLabel(metadata); labelled != nil {
		return labelled, nil
	}
	return metadata, nil
}

func findDocumentLabel(value common.TransactionMetadatum) common.TransactionMetadatum {
	if m, ok := value.(common.MetaMap); ok {
		for _, pair := range m.Pairs {
			if key, ok := pair.Key.(common.MetaInt); ok && key.Value.IsUint64() && key.Value.Uint64() == documentLabel {
				return pair.Value
			}
		}
	}
	return nil
}

func metadatumDocument(label common.TransactionMetadatum, txHash string) (metadataDocument, error) {
	value, err := metadatumJSON(label)
	if err != nil {
		return metadataDocument{}, fmt.Errorf("The label %d metadata in the CBOR of the transaction %s cannot be read (%v).", documentLabel, txHash, err)
	}
	return documentFromMetadata(value)
}

// metadatumJSON converts metadata to the same no-schema representation as
// Koios, so a byte string gets the same refusal in either source.
func metadatumJSON(value common.TransactionMetadatum) (any, error) {
	switch v := value.(type) {
	case common.MetaInt:
		return json.Number(v.Value.String()), nil
	case common.MetaBytes:
		if len(v.Value) <= documentChunkBytes {
			return "0x" + hex.EncodeToString(v.Value), nil
		}
	case common.MetaText:
		if len(v.Value) <= documentChunkBytes {
			return v.Value, nil
		}
	case common.MetaList:
		items := make([]any, len(v.Items))
		for i, item := range v.Items {
			var err error
			if items[i], err = metadatumJSON(item); err != nil {
				return nil, err
			}
		}
		return items, nil
	case common.MetaMap:
		items := make(map[string]any, len(v.Pairs))
		for _, pair := range v.Pairs {
			key, err := metadatumJSON(pair.Key)
			if err != nil {
				return nil, err
			}
			var text string
			switch key := key.(type) {
			case string:
				text = key
			case json.Number:
				text = string(key)
			default:
				return nil, errors.New("unsupported metadata map key")
			}
			if items[text], err = metadatumJSON(pair.Value); err != nil {
				return nil, err
			}
		}
		return items, nil
	default:
		return nil, errors.New("unsupported metadatum")
	}
	return nil, errors.New("metadata text or byte string is more than 64 bytes")
}
