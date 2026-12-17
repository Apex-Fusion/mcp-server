package marketplace

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

type advertCommonInput struct {
	ChangeAddress string        `json:"changeAddress"`
	ValidMinutes  advertInteger `json:"valid_minutes"`
}

type advertPostInput struct {
	advertCommonInput
	advertTermsInput
	DID      string         `json:"did"`
	Supplier string         `json:"supplier_key_hash"`
	Deposit  *advertInteger `json:"deposit_lovelace"`
}

type advertLegacyPostInput struct {
	ChangeAddress string `json:"changeAddress"`
	advertTermsInput
}

type advertUpdateInput struct {
	advertCommonInput
	advertTermsInput
	Ref     string         `json:"advert_ref"`
	Status  *string        `json:"status"`
	Deposit *advertInteger `json:"deposit_lovelace"`
}

type advertRetireInput struct {
	advertCommonInput
	Ref string `json:"advert_ref"`
}

type advertTermsInput struct {
	Capability      *advertInputText `json:"capability_id"`
	Model           *advertInputText `json:"model"`
	Endpoint        *advertInputText `json:"endpoint_url"`
	DetailURI       *advertInputText `json:"detail_uri"`
	DetailHash      string           `json:"detail_hash"`
	MaxOutputTokens *advertInteger   `json:"max_output_tokens"`
	MaxProcessingMS *advertInteger   `json:"max_processing_ms"`
	Price           *advertInteger   `json:"price_lovelace"`
	SupplierBond    *advertInteger   `json:"supplier_bond_lovelace"`
	BuyerBond       *advertInteger   `json:"buyer_bond_lovelace"`
}

func (in advertTermsInput) detailHash() (string, error) {
	if in.DetailURI == nil {
		return in.DetailHash, nil
	}
	return advertDetailHashFor(in.DetailURI.value, in.DetailHash)
}

func (in advertTermsInput) apply(a *Advert, detailHash string) error {
	for _, f := range [...]struct {
		name string
		in   *advertInputText
		out  *string
	}{
		{"capability_id", in.Capability, &a.Capability}, {"model", in.Model, &a.Model},
		{"endpoint_url", in.Endpoint, &a.Endpoint}, {"detail_uri", in.DetailURI, &a.DetailURI},
	} {
		if f.in != nil {
			if !f.in.exact {
				return advertTextEncodingError(f.name)
			}
			*f.out = f.in.value
		}
	}
	for _, f := range [...]struct {
		in  *advertInteger
		out *int64
	}{
		{in.MaxOutputTokens, &a.MaxOutputTokens}, {in.MaxProcessingMS, &a.MaxProcessingMS}, {in.Price, &a.Price},
		{in.SupplierBond, &a.SupplierBond}, {in.BuyerBond, &a.BuyerBond},
	} {
		if f.in != nil {
			*f.out = int64(*f.in)
		}
	}
	if detailHash != "" {
		a.DetailHash = detailHash
	}
	return nil
}

type advertInteger int64

func (i *advertInteger) UnmarshalJSON(raw []byte) error {
	// The schema validates integer values, not the spelling of a JSON number.
	// Accept 60001.0 and 6.0001e4 like an integer input in the TS tool.
	var v float64
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	if v < -advertMaxSafeInteger || v > advertMaxSafeInteger || v != math.Trunc(v) {
		return errors.New("expected a whole number in the safe range")
	}
	*i = advertInteger(v)
	return nil
}

type advertInputText struct {
	value string
	exact bool
}

func (s *advertInputText) UnmarshalJSON(raw []byte) error {
	if err := json.Unmarshal(raw, &s.value); err != nil {
		return err
	}
	// Go's JSON decoder silently replaces an unpaired surrogate with U+FFFD.
	// An actual U+FFFD is valid input, so check the original escapes when needed.
	s.exact = !strings.ContainsRune(s.value, utf8.RuneError) || advertJSONUnicodeValid(raw)
	return nil
}

func advertJSONUnicodeValid(raw []byte) bool {
	if !utf8.Valid(raw) {
		return false
	}
	for i := 1; i < len(raw)-1; i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if raw[i] != 'u' {
			continue
		}
		// All escapes are syntactically valid: Unmarshal checked them first.
		code, _ := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		i += 4
		if code >= 0xdc00 && code <= 0xdfff {
			return false
		}
		if code < 0xd800 || code > 0xdbff {
			continue
		}
		if i+6 >= len(raw)-1 || raw[i+1] != '\\' || raw[i+2] != 'u' {
			return false
		}
		low, _ := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
		if low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}
