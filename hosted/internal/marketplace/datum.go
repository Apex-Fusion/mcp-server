package marketplace

import (
	"encoding/hex"
	"fmt"
	"math"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/plutigo/data"
	"github.com/fxamacker/cbor/v2"
)

const (
	escrowBuyer = iota
	escrowSupplier
	escrowAdvertRef
	escrowCapability
	escrowRequestHash
	escrowPromptHash
	escrowPayment
	escrowBuyerBond
	escrowSupplierBond
	escrowDeliverBy
	escrowPostedAt
	escrowSubmittedAt
	escrowReceiptHash
	escrowState
	escrowAgentID
	escrowRefund
)

const (
	escrowOpen = iota
	escrowClaimed
	escrowSubmitted
)

var escrowStateNames = [...]string{"Open", "Claimed", "Submitted", "Accepted", "Reclaimed", "Released"}

var escrowKeptFields = [...]string{
	escrowBuyer:        "buyer_pkh",
	escrowSupplier:     "supplier_pkh",
	escrowAdvertRef:    "advert_ref",
	escrowCapability:   "capability_id",
	escrowRequestHash:  "request_spec_hash",
	escrowPromptHash:   "prompt_hash",
	escrowPayment:      "payment_lovelace",
	escrowBuyerBond:    "buyer_bond_lovelace",
	escrowSupplierBond: "supplier_bond_lovelace",
	escrowDeliverBy:    "deliver_by",
	escrowPostedAt:     "posted_at",
	escrowAgentID:      "agent_id",
	escrowRefund:       "refund",
}

var escrowCBOR = func() cbor.DecMode {
	mode, err := (cbor.DecOptions{MaxNestedLevels: 64}).DecMode()
	if err != nil {
		panic(err)
	}
	return mode
}()

type escrowDatum struct {
	constr                         *data.Constr
	state                          int
	price, buyerBond, supplierBond int64
	submittedAt                    int64
	hasSubmittedAt                 bool
	refund                         *escrowRefundTarget
}

type escrowRefundTarget struct {
	address common.Address
	pointer bool
	inline  bool
}

func decodeEscrowDatum(raw []byte, identity bool) (escrowDatum, error) {
	if err := escrowCBOR.Wellformed(raw); err != nil {
		return escrowDatum{}, err
	}
	value, err := data.Decode(raw)
	if err != nil {
		return escrowDatum{}, err
	}
	count := escrowAgentID
	if identity {
		count = escrowRefund + 1
	}
	c, err := escrowConstructor(value, 0, count, "escrow")
	if err != nil {
		return escrowDatum{}, err
	}
	f := c.Fields
	if err := checkEscrowBytes(f[escrowBuyer], common.AddressHashSize, "buyer_pkh"); err != nil {
		return escrowDatum{}, err
	}
	if err := checkEscrowBytes(f[escrowSupplier], common.AddressHashSize, "supplier_pkh"); err != nil {
		return escrowDatum{}, err
	}
	advert, err := escrowConstructor(f[escrowAdvertRef], 0, 2, "advert_ref")
	if err != nil {
		return escrowDatum{}, err
	}
	if err := checkEscrowBytes(advert.Fields[0], 32, "advert_ref transaction hash"); err != nil {
		return escrowDatum{}, err
	}
	if _, err := escrowInteger(advert.Fields[1], math.MaxUint32, "advert_ref index"); err != nil {
		return escrowDatum{}, err
	}
	for i := escrowCapability; i <= escrowPromptHash; i++ {
		if err := checkEscrowBytes(f[i], 0, escrowKeptFields[i]); err != nil {
			return escrowDatum{}, err
		}
	}
	out := escrowDatum{constr: c}
	for i, amount := range []*int64{&out.price, &out.buyerBond, &out.supplierBond} {
		*amount, err = escrowInteger(f[escrowPayment+i], math.MaxInt64, escrowKeptFields[escrowPayment+i])
		if err != nil {
			return escrowDatum{}, err
		}
	}
	// Keep time arithmetic exact and leave room for the validity window.
	const maxTime = 1<<53 - 1
	for i := escrowDeliverBy; i <= escrowPostedAt; i++ {
		if _, err := escrowInteger(f[i], maxTime, escrowKeptFields[i]); err != nil {
			return escrowDatum{}, err
		}
	}
	submitted, err := escrowOption(f[escrowSubmittedAt], "submitted_at")
	if err != nil {
		return escrowDatum{}, err
	}
	if submitted != nil {
		out.submittedAt, err = escrowInteger(submitted, maxTime, "submitted_at")
		if err != nil {
			return escrowDatum{}, err
		}
		out.hasSubmittedAt = true
	}
	receipt, err := escrowOption(f[escrowReceiptHash], "result_receipt_hash")
	if err != nil {
		return escrowDatum{}, err
	}
	if receipt != nil {
		if err := checkEscrowBytes(receipt, 0, "result_receipt_hash"); err != nil {
			return escrowDatum{}, err
		}
	}
	state, ok := f[escrowState].(*data.Constr)
	if !ok || !state.Tag.IsUint64() || state.Tag.Uint64() >= uint64(len(escrowStateNames)) || len(state.Fields) != 0 {
		return escrowDatum{}, fmt.Errorf("state: expected an escrow state")
	}
	out.state = int(state.Tag.Uint64())
	if identity {
		if err := checkEscrowBytes(f[escrowAgentID], 32, "agent_id"); err != nil {
			return escrowDatum{}, err
		}
		out.refund, err = decodeEscrowRefund(f[escrowRefund])
		if err != nil {
			return escrowDatum{}, err
		}
	}
	return out, nil
}

func (d escrowDatum) fieldHex(field int) string {
	return hex.EncodeToString(d.constr.Fields[field].(*data.ByteString).Inner)
}

func (d escrowDatum) carries(root escrowDatum) bool {
	for _, i := range [...]int{escrowAdvertRef, escrowBuyer, escrowPostedAt, escrowPromptHash} {
		if !d.constr.Fields[i].Equal(root.constr.Fields[i]) {
			return false
		}
	}
	return true
}

func (d escrowDatum) changedFields(root escrowDatum) []string {
	var changed []string
	for i, f := range d.constr.Fields {
		if name := escrowKeptFields[i]; name != "" && !f.Equal(root.constr.Fields[i]) {
			changed = append(changed, name)
		}
	}
	return changed
}

func escrowConstructor(value data.PlutusData, tag uint64, count int, name string) (*data.Constr, error) {
	if c, ok := value.(*data.Constr); ok && c.Tag.IsUint64() && c.Tag.Uint64() == tag && len(c.Fields) == count {
		return c, nil
	}
	return nil, fmt.Errorf("%s: expected constructor %d with %d fields", name, tag, count)
}

func escrowOption(value data.PlutusData, name string) (data.PlutusData, error) {
	if c, ok := value.(*data.Constr); ok && c.Tag.IsUint64() {
		switch tag := c.Tag.Uint64(); {
		case tag == 0 && len(c.Fields) == 1:
			return c.Fields[0], nil
		case tag == 1 && len(c.Fields) == 0:
			return nil, nil
		}
	}
	return nil, fmt.Errorf("%s: malformed option", name)
}

func checkEscrowBytes(value data.PlutusData, size int, name string) error {
	b, ok := value.(*data.ByteString)
	if !ok || size != 0 && len(b.Inner) != size {
		return fmt.Errorf("%s: invalid byte string", name)
	}
	return nil
}

func escrowInteger(value data.PlutusData, maxValue int64, name string) (int64, error) {
	if n, ok := value.(*data.Integer); ok && n.Inner.IsInt64() {
		if i := n.Inner.Int64(); i >= 0 && i <= maxValue {
			return i, nil
		}
	}
	return 0, fmt.Errorf("%s: expected an integer from 0 to %d", name, maxValue)
}

func decodeEscrowRefund(value data.PlutusData) (*escrowRefundTarget, error) {
	refund, err := escrowOption(value, "refund")
	if refund == nil || err != nil {
		return nil, err
	}
	fields, err := escrowConstructor(refund, 0, 2, "refund")
	if err != nil {
		return nil, err
	}
	address, pointer, err := decodeRefundAddress(fields.Fields[0])
	if err != nil {
		return nil, err
	}
	inline, err := escrowOption(fields.Fields[1], "refund datum")
	if err != nil {
		return nil, err
	}
	return &escrowRefundTarget{address: address, pointer: pointer, inline: inline != nil}, nil
}

func decodeRefundAddress(value data.PlutusData) (common.Address, bool, error) {
	fields, err := escrowConstructor(value, 0, 2, "refund address")
	if err != nil {
		return common.Address{}, false, err
	}
	payment, paymentTag, err := refundCredential(fields.Fields[0], "refund payment credential")
	if err != nil {
		return common.Address{}, false, err
	}
	stakeValue, err := escrowOption(fields.Fields[1], "refund stake credential")
	if err != nil {
		return common.Address{}, false, err
	}
	addressType := uint8(common.AddressTypeKeyNone) + paymentTag
	var stake []byte
	if stakeValue != nil {
		c, ok := stakeValue.(*data.Constr)
		if !ok || !c.Tag.IsUint64() {
			return common.Address{}, false, fmt.Errorf("refund stake credential: expected inline or pointer")
		}
		switch tag := c.Tag.Uint64(); {
		case tag == 0 && len(c.Fields) == 1:
			var stakeTag uint8
			stake, stakeTag, err = refundCredential(c.Fields[0], "refund stake credential")
			if err != nil {
				return common.Address{}, false, err
			}
			addressType = paymentTag + 2*stakeTag
		case tag == 1 && len(c.Fields) == 3:
			for _, component := range c.Fields {
				if _, err := escrowInteger(component, math.MaxInt64, "refund stake pointer"); err != nil {
					return common.Address{}, false, err
				}
			}
			return common.Address{}, true, nil
		default:
			return common.Address{}, false, fmt.Errorf("refund stake credential: expected inline or pointer")
		}
	}
	address, err := common.NewAddressFromParts(addressType, common.AddressNetworkMainnet, payment, stake)
	return address, false, err
}

func refundCredential(value data.PlutusData, name string) ([]byte, uint8, error) {
	if c, ok := value.(*data.Constr); ok && c.Tag.IsUint64() && c.Tag.Uint64() <= 1 && len(c.Fields) == 1 {
		if b, ok := c.Fields[0].(*data.ByteString); ok && len(b.Inner) == common.AddressHashSize {
			return b.Inner, uint8(c.Tag.Uint64()), nil
		}
	}
	return nil, 0, fmt.Errorf("%s: expected a key or script hash", name)
}

// Take the original inline datum from the node's CBOR. Re-encoding the
// decoded Plutus value can change integer widths and collection framing.
func escrowInlineRefund(raw []byte) ([]byte, error) {
	var err error
	for _, i := range [...]int{escrowRefund, 0, 1, 0} {
		raw, err = escrowRawField(raw, i)
		if err != nil {
			return nil, err
		}
	}
	return raw, nil
}

func escrowRawField(raw []byte, index int) ([]byte, error) {
	var tag cbor.RawTag
	if err := escrowCBOR.Unmarshal(raw, &tag); err != nil {
		return nil, err
	}
	content := tag.Content
	if tag.Number == 102 {
		var extended []cbor.RawMessage
		if err := escrowCBOR.Unmarshal(content, &extended); err != nil || len(extended) != 2 {
			return nil, fmt.Errorf("invalid Plutus constructor")
		}
		content = extended[1]
	}
	var fields []cbor.RawMessage
	if err := escrowCBOR.Unmarshal(content, &fields); err != nil || index >= len(fields) {
		return nil, fmt.Errorf("missing Plutus constructor field")
	}
	return fields[index], nil
}
