package marketplace

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"unicode/utf8"

	"github.com/blinklabs-io/plutigo/data"
	textunicode "golang.org/x/text/encoding/unicode"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
)

const (
	advertSupplier = iota
	advertCapability
	advertModel
	advertOutputTokens
	advertProcessingMS
	advertPrice
	advertSupplierBond
	advertBuyerBond
	advertEndpoint
	advertDetailURI
	advertDetailHash
	advertTime
	advertStatus
	advertAgentID
)

const advertMaxSafeInteger = 1<<53 - 1

// Advert holds both layouts. AgentID is empty in the legacy layout.
type Advert struct {
	Supplier, Capability, Model, Endpoint, DetailURI, DetailHash, Status, AgentID  string
	MaxOutputTokens, MaxProcessingMS, Price, SupplierBond, BuyerBond, AdvertisedAt int64
}

// Archived adverts can contain arbitrary Plutus integers. Read tools can show
// them even when they do not fit the type that the builders use for amounts.
type advertWide struct {
	Price, SupplierBond, BuyerBond, AdvertisedAt *big.Int
}

func (w advertWide) checkRange() error {
	for _, f := range [...]struct {
		name  string
		value *big.Int
	}{
		{"price", w.Price}, {"supplier_bond", w.SupplierBond}, {"buyer_bond", w.BuyerBond}, {"advertised_at", w.AdvertisedAt},
	} {
		if f.value != nil {
			return fmt.Errorf("advert.%s: integer outside the 64-bit range", f.name)
		}
	}
	return nil
}

// DecodeAdvert reads either layout without applying the rules for new posts.
func DecodeAdvert(raw []byte) (Advert, error) {
	a, wide, err := decodeAdvertWithWide(raw)
	if err != nil {
		return Advert{}, err
	}
	if err := wide.checkRange(); err != nil {
		return Advert{}, err
	}
	return a, nil
}

func decodeAdvertWithWide(raw []byte) (Advert, advertWide, error) {
	return decodeAdvertLayout(raw, 0)
}

func advertFields(raw []byte, count int) ([]plutus.Data, error) {
	parsed, err := plutus.Decode(raw)
	if err != nil {
		return nil, err
	}
	tag, fields, err := plutus.Tag(parsed)
	if err != nil {
		return nil, errors.New("advert: expected constructor")
	}
	if count != 0 {
		if tag != 0 || len(fields) != count {
			return nil, fmt.Errorf("advert: expected Constr 0 with %d fields, got %d/%d", count, tag, len(fields))
		}
	} else if tag != 0 || len(fields) != advertAgentID && len(fields) != advertAgentID+1 {
		return nil, fmt.Errorf("advert: expected Constr 0 with 13 (legacy) or 14 (identity) fields, got %d/%d", tag, len(fields))
	}
	return fields, nil
}

func decodeAdvertLayout(raw []byte, count int) (Advert, advertWide, error) {
	fields, err := advertFields(raw, count)
	if err != nil {
		return Advert{}, advertWide{}, err
	}
	var a Advert
	var wide advertWide
	status, _, err := plutus.Tag(fields[advertStatus])
	switch {
	case err != nil:
		return Advert{}, advertWide{}, errors.New("advert.status: expected constructor")
	case status == 0:
		a.Status = "Active"
	case status == 1:
		a.Status = "Retired"
	default:
		return Advert{}, advertWide{}, fmt.Errorf("advert.status: unknown tag %d", status)
	}
	for _, f := range [...]struct {
		index int
		name  string
		out   *string
	}{
		{advertSupplier, "supplier_pkh", &a.Supplier}, {advertCapability, "capability_id", &a.Capability}, {advertModel, "model", &a.Model},
		{advertEndpoint, "endpoint_url", &a.Endpoint}, {advertDetailURI, "detail_uri", &a.DetailURI}, {advertDetailHash, "detail_hash", &a.DetailHash},
	} {
		b, ok := fields[f.index].(*data.ByteString)
		if !ok {
			return Advert{}, advertWide{}, fmt.Errorf("advert.%s: expected bytes", f.name)
		}
		if f.index == advertSupplier || f.index == advertDetailHash {
			*f.out = hex.EncodeToString(b.Inner)
		} else {
			*f.out = advertDecodeText(b.Inner)
		}
	}
	for _, f := range [...]struct {
		index int
		name  string
		out   *int64
		wide  **big.Int
	}{
		{advertOutputTokens, "max_output_tokens", &a.MaxOutputTokens, nil}, {advertProcessingMS, "max_processing_ms", &a.MaxProcessingMS, nil},
		{advertPrice, "price", &a.Price, &wide.Price}, {advertSupplierBond, "supplier_bond", &a.SupplierBond, &wide.SupplierBond},
		{advertBuyerBond, "buyer_bond", &a.BuyerBond, &wide.BuyerBond}, {advertTime, "advertised_at", &a.AdvertisedAt, &wide.AdvertisedAt},
	} {
		n, ok := fields[f.index].(*data.Integer)
		if !ok {
			return Advert{}, advertWide{}, fmt.Errorf("advert.%s: expected integer", f.name)
		}
		if !n.Inner.IsInt64() {
			if f.wide == nil {
				return Advert{}, advertWide{}, fmt.Errorf("advert.%s: integer outside the safe range", f.name)
			}
			*f.wide = n.Inner
			continue
		}
		value := n.Inner.Int64()
		if f.wide == nil && (value < -advertMaxSafeInteger || value > advertMaxSafeInteger) {
			return Advert{}, advertWide{}, fmt.Errorf("advert.%s: integer outside the safe range", f.name)
		}
		*f.out = value
	}
	if len(fields) == advertAgentID+1 {
		a.AgentID, err = plutus.Hex(fields[advertAgentID], 32)
		if err != nil {
			return Advert{}, advertWide{}, fmt.Errorf("advert.agent_id: %w", err)
		}
	}
	return a, wide, nil
}

const advertBOM = "\ufeff"

// Lucid decodes UTF-8 with TextDecoder: replace malformed sequences and drop a
// leading BOM. Hiring uses the separate exact-byte check below.
func advertDecodeText(raw []byte) string {
	if utf8.Valid(raw) {
		return string(bytes.TrimPrefix(raw, []byte(advertBOM)))
	}
	text, _ := textunicode.UTF8BOM.NewDecoder().Bytes(raw)
	return string(text)
}

func advertTextFieldsRoundTrip(raw []byte) bool {
	fields, err := advertFields(raw, 0)
	if err != nil {
		return false
	}
	for _, i := range [...]int{advertCapability, advertModel, advertEndpoint, advertDetailURI} {
		b, ok := fields[i].(*data.ByteString)
		if !ok || !utf8.Valid(b.Inner) || bytes.HasPrefix(b.Inner, []byte(advertBOM)) {
			return false
		}
	}
	return true
}

// EncodeAdvert preserves the legacy encoder's definite arrays and wide
// integers, or writes Aiken-style Plutus Data when the advert names its agent.
func EncodeAdvert(a Advert) ([]byte, error) {
	var status uint
	switch a.Status {
	case "Active":
	case "Retired":
		status = 1
	default:
		return nil, fmt.Errorf("advert.status: unknown status %q", a.Status)
	}
	supplier, err := hex.DecodeString(a.Supplier)
	if err != nil {
		return nil, errors.New("advert.supplier_pkh: expected even-length hex")
	}
	detailHash, err := hex.DecodeString(a.DetailHash)
	if err != nil {
		return nil, errors.New("advert.detail_hash: expected even-length hex")
	}
	if a.AgentID != "" {
		agent := plutus.Bytes(a.AgentID)
		if len(a.AgentID) != 64 || a.AgentID != strings.ToLower(a.AgentID) || agent == nil {
			return nil, errors.New("advert.agent_id: expected 32 bytes of lowercase hex")
		}
		return plutus.Encode(plutus.Constr(0,
			&data.ByteString{Inner: supplier}, &data.ByteString{Inner: []byte(a.Capability)}, &data.ByteString{Inner: []byte(a.Model)},
			plutus.Int(a.MaxOutputTokens), plutus.Int(a.MaxProcessingMS), plutus.Int(a.Price), plutus.Int(a.SupplierBond), plutus.Int(a.BuyerBond),
			&data.ByteString{Inner: []byte(a.Endpoint)}, &data.ByteString{Inner: []byte(a.DetailURI)}, &data.ByteString{Inner: detailHash},
			plutus.Int(a.AdvertisedAt), plutus.Constr(status), agent,
		))
	}
	for _, field := range [...]int{len(supplier), len(a.Capability), len(a.Model), len(a.Endpoint), len(a.DetailURI), len(detailHash)} {
		if field >= 65_536 {
			return nil, fmt.Errorf("datum bytestring too long: %d bytes", field)
		}
	}
	for _, n := range [...]int64{a.MaxOutputTokens, a.MaxProcessingMS, a.Price, a.SupplierBond, a.BuyerBond, a.AdvertisedAt} {
		if n < 0 {
			return nil, fmt.Errorf("datum integer out of uint64 range: %d", n)
		}
	}
	out := make([]byte, 0, 78+len(supplier)+len(a.Capability)+len(a.Model)+len(a.Endpoint)+len(a.DetailURI)+len(detailHash))
	out = append(out, 0xd8, 0x79, 0x8d) // Constr 0, 13 fields.
	out = appendLegacyDatumBytes(out, supplier)
	out = appendLegacyDatumBytes(out, []byte(a.Capability))
	out = appendLegacyDatumBytes(out, []byte(a.Model))
	for _, n := range [...]int64{a.MaxOutputTokens, a.MaxProcessingMS, a.Price, a.SupplierBond, a.BuyerBond} {
		out = appendLegacyDatumUint(out, uint64(n))
	}
	out = appendLegacyDatumBytes(out, []byte(a.Endpoint))
	out = appendLegacyDatumBytes(out, []byte(a.DetailURI))
	out = appendLegacyDatumBytes(out, detailHash)
	out = appendLegacyDatumUint(out, uint64(a.AdvertisedAt))
	return append(out, 0xd8, 0x79+byte(status), 0x80), nil
}

func appendLegacyDatumBytes(dst, value []byte) []byte {
	switch n := len(value); {
	case n < 24:
		dst = append(dst, 0x40+byte(n))
	case n < 256:
		dst = append(dst, 0x58, byte(n))
	default:
		dst = binary.BigEndian.AppendUint16(append(dst, 0x59), uint16(n))
	}
	return append(dst, value...)
}

func appendLegacyDatumUint(dst []byte, n uint64) []byte {
	return binary.BigEndian.AppendUint64(append(dst, 0x1b), n)
}
