package marketplace

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"

	"github.com/blinklabs-io/plutigo/data"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const (
	postBufferMS      int64 = 180_000
	postProcessingMax int64 = 86_400_000
	postEscrowCap     int64 = 10_000_000_000
	postMaxSafeMS     int64 = 1<<53 - 1
)

type postLayout uint8

const (
	postLegacy postLayout = iota
	postIdentity
	postVault
)

// EscrowPlan is an Open escrow and the terms the buyer can verify before signing.
type EscrowPlan struct {
	Supplier, EndpointHost, Capability, PromptHash string
	Price, SupplierBond, BuyerBond, Lock           int64
	DeliverBy, ValidTo                             int64
	Datum                                          []byte
}

// PlanRefusal distinguishes advert terms and the value cap from other failures.
type PlanRefusal struct {
	Fault   string
	message string
}

func (e *PlanRefusal) Error() string { return e.message }

func postCheckParties(a Advert, ref, buyer string) error {
	if a.Status != "Active" {
		return &PlanRefusal{"advert_retired", fmt.Sprintf("Advert %s is retired; pick another supplier.", ref)}
	}
	if a.Supplier == buyer {
		return &PlanRefusal{"buyer_is_supplier", "The buyer cannot be the supplier of the same advert."}
	}
	return nil
}

func postCheckProcessing(a Advert, ref string) error {
	switch n := a.MaxProcessingMS; {
	case n < 0:
		return &PlanRefusal{"advert_terms", fmt.Sprintf("Advert %s has an unusable processing window (%d ms).", ref, n)}
	case n > postProcessingMax:
		return &PlanRefusal{"advert_terms", fmt.Sprintf("Advert %s advertises a processing window of %d ms, longer than the %d ms (24 h) a Post will lock funds for.", ref, n, postProcessingMax)}
	}
	return nil
}

func postRequireEndpoint(a Advert, ref string) (string, error) {
	host := outbound.URLHost(a.Endpoint)
	if host == "" {
		return "", &PlanRefusal{"advert_terms", fmt.Sprintf("Advert %s has an endpoint that is not a usable URL with a host, so a job could not be delivered to it.", ref)}
	}
	return host, nil
}

func postRef(ref string) (escrowOutputRef, error) {
	r, ok := parseEscrowRef(ref)
	if !ok {
		return escrowOutputRef{}, fmt.Errorf("Invalid out ref \"%s\": expected <64-hex txid>#<index>", ref)
	}
	return r, nil
}

func planPostEscrow(a Advert, ref, buyer, payload string, now int64, deadline *int64, refundAddress string) (EscrowPlan, error) {
	if err := postCheckParties(a, ref, buyer); err != nil {
		return EscrowPlan{}, err
	}
	if payload == "" {
		return EscrowPlan{}, errors.New("payload must be a non-empty string")
	}
	if now < -postMaxSafeMS || now > postMaxSafeMS {
		return EscrowPlan{}, errors.New("nowMs must be a whole number of POSIX milliseconds")
	}
	if deadline != nil && (*deadline < -postMaxSafeMS || *deadline > postMaxSafeMS) {
		return EscrowPlan{}, errors.New("deliver_by must be a whole number of POSIX milliseconds")
	}
	r, err := postRef(ref)
	if err != nil {
		return EscrowPlan{}, err
	}
	if err := postCheckProcessing(a, ref); err != nil {
		return EscrowPlan{}, err
	}
	host, err := postRequireEndpoint(a, ref)
	if err != nil {
		return EscrowPlan{}, err
	}
	deliver := now + a.MaxProcessingMS + postBufferMS
	if deadline != nil {
		deliver = *deadline
		if constMax := postProcessingMax + postBufferMS; deliver-now > constMax {
			return EscrowPlan{}, fmt.Errorf("deliver_by is %d ms from now, more than the %d ms (24 h plus the buffer) a Post will lock funds for; deliver_by is POSIX milliseconds, check the unit.", deliver-now, constMax)
		}
	}
	if deliver > postMaxSafeMS || deliver <= now+a.MaxProcessingMS {
		return EscrowPlan{}, fmt.Errorf("deliver_by must leave the supplier its full window of %d ms", a.MaxProcessingMS)
	}
	layout := postLegacy
	if a.AgentID != "" {
		layout = postIdentity
	}
	return postPlan(a, r, buyer, payload, host, now, deliver, min(now+postBufferMS, deliver-a.MaxProcessingMS), refundAddress, nil, layout, true)
}

// PlanVaultEscrow leaves the full processing window after the latest valid Pay.
// The vault's escrow output must equal the sum in its datum, so any lock floor
// excess becomes part of the refundable buyer bond. capped=false lets Pay's
// validator decide the value cap when the caller requests ledger_decides.
func PlanVaultEscrow(a Advert, ref, buyer, payload string, lo, hi int64, refundAddress string, refundDatum []byte, capped bool) (EscrowPlan, error) {
	if payload == "" {
		return EscrowPlan{}, errors.New("payload must be a non-empty string")
	}
	if err := postCheckProcessing(a, ref); err != nil {
		return EscrowPlan{}, err
	}
	host, err := postRequireEndpoint(a, ref)
	if err != nil {
		return EscrowPlan{}, err
	}
	if err := postCheckParties(a, ref, buyer); err != nil {
		return EscrowPlan{}, err
	}
	r, err := postRef(ref)
	if err != nil {
		return EscrowPlan{}, err
	}
	return postPlan(a, r, buyer, payload, host, lo+60_000, hi+a.MaxProcessingMS+postBufferMS, hi, refundAddress, refundDatum, postVault, capped)
}

func postUnfit(ref string, cause error) error {
	return &PlanRefusal{"advert_terms", fmt.Sprintf("Advert %s cannot be posted: its terms do not fit an escrow datum (%s).", ref, cause)}
}

func postCapRefusal(ref, amount string, layout postLayout) error {
	why := fmt.Sprintf("Advert %s asks for price + both bonds of %s, above the %s value cap of an escrow (F-29)", ref, amount, render.AP3X(postEscrowCap))
	switch layout {
	case postVault:
		why += ": such an escrow cannot be claimed, so it is not built. The vault contract refuses the same payment on chain (Pay: payment + both bonds of an escrow output is at most 10,000 AP3X). Pass ledger_decides: true to let the node judge it."
	case postIdentity:
		why += ": such an escrow cannot be claimed, so it is not built. The escrow contract refuses to claim an escrow above the cap on chain (Claim: payment + both bonds is at most 10,000 AP3X)."
	case postLegacy:
		why += ". The builder refuses to build it. The legacy escrow contract has no value cap."
	}
	return &PlanRefusal{"value_cap", why}
}

func postEconomic(a Advert) (int64, bool) {
	sum := uint64(a.Price) + uint64(a.BuyerBond)
	if sum > math.MaxInt64 || uint64(a.SupplierBond) > math.MaxInt64-sum {
		return 0, false
	}
	return int64(sum) + a.SupplierBond, true
}

func postLargeAmount(a Advert) string {
	var sum, part, whole, fraction big.Int
	sum.SetInt64(a.Price)
	sum.Add(&sum, part.SetInt64(a.BuyerBond))
	sum.Add(&sum, part.SetInt64(a.SupplierBond))
	whole.QuoRem(&sum, part.SetInt64(1_000_000), &fraction)
	ap3x := whole.String()
	if fraction.Sign() != 0 {
		ap3x += strings.TrimRight(fmt.Sprintf(".%06d", fraction.Int64()), "0")
	}
	return fmt.Sprintf("%s AP3X (%s lovelace)", ap3x, &sum)
}

func postPlan(a Advert, r escrowOutputRef, buyer, payload, host string, posted, deliver, validTo int64, refundAddress string, refundDatum []byte, layout postLayout, capped bool) (EscrowPlan, error) {
	prompt := PromptHash(payload)
	identity := layout != postLegacy
	open, err := postEscrowOpen(a, r, buyer, RequestSpecHash(a), prompt, posted, deliver, refundAddress, refundDatum, identity)
	if err != nil {
		return EscrowPlan{}, postUnfit(r.String(), err)
	}
	economic, ok := postEconomic(a)
	if !ok {
		if capped {
			return EscrowPlan{}, postCapRefusal(r.String(), postLargeAmount(a), layout)
		}
		return EscrowPlan{}, postUnfit(r.String(), errors.New("the sum of price and both bonds exceeds the supported lovelace range"))
	}
	lock := postLockFloor(open.Fields, economic, identity)
	bond := a.BuyerBond
	if layout == postVault && lock > economic {
		bond += lock - economic
		open.Fields[escrowBuyerBond] = plutus.Int(bond)
		economic = lock
	}
	if capped && economic > postEscrowCap {
		return EscrowPlan{}, postCapRefusal(r.String(), render.AP3X(economic), layout)
	}
	var raw []byte
	if identity {
		raw, err = plutus.Encode(open)
	} else {
		raw = postAppendLegacyDatum(make([]byte, 0, postPlutusMaxSize(open, false)), open)
	}
	if err != nil {
		return EscrowPlan{}, postUnfit(r.String(), err)
	}
	return EscrowPlan{
		Supplier: a.Supplier, EndpointHost: host, Capability: a.Capability, PromptHash: prompt,
		Price: a.Price, BuyerBond: bond, SupplierBond: a.SupplierBond, Lock: lock,
		DeliverBy: deliver, ValidTo: validTo, Datum: raw,
	}, nil
}

// IdentityEscrowDatum encodes an Open datum without changing the advert's
// amounts. The vault reader uses it to measure the smallest possible payment.
func IdentityEscrowDatum(a Advert, ref, buyer, requestHash, promptHash string, postedAt, deliverBy int64, refundAddress string, refundDatum []byte) ([]byte, error) {
	r, err := postRef(ref)
	if err != nil {
		return nil, err
	}
	open, err := postEscrowOpen(a, r, buyer, requestHash, promptHash, postedAt, deliverBy, refundAddress, refundDatum, true)
	if err != nil {
		return nil, err
	}
	return plutus.Encode(open)
}

func postEscrowOpen(a Advert, ref escrowOutputRef, buyer, requestHash, promptHash string, posted, deliver int64, refundAddress string, refundDatum []byte, identity bool) (*data.Constr, error) {
	for _, n := range [...]int64{a.Price, a.BuyerBond, a.SupplierBond} {
		if n < 0 {
			if identity {
				return nil, errors.New("a negative amount")
			}
			return nil, fmt.Errorf("datum integer out of uint64 range: %d", n)
		}
	}
	if !identity {
		if n := min(posted, deliver); n < 0 {
			return nil, fmt.Errorf("datum integer out of uint64 range: %d", n)
		}
		if n := len(a.Capability); n >= 65536 {
			return nil, fmt.Errorf("datum bytestring too long: %d bytes", n)
		}
	}
	count := escrowAgentID
	if identity {
		count = escrowRefund + 1
	}
	fields := make([]plutus.Data, count)
	for _, item := range [...]struct {
		index int
		value string
		size  int
	}{
		{escrowBuyer, buyer, 28}, {escrowSupplier, a.Supplier, 28},
		{escrowRequestHash, requestHash, 32}, {escrowPromptHash, promptHash, 32},
	} {
		b, err := hex.DecodeString(item.value)
		if err != nil || len(b) != item.size {
			return nil, fmt.Errorf("%s: expected %d bytes of hex", escrowKeptFields[item.index], item.size)
		}
		fields[item.index] = &data.ByteString{Inner: b}
	}
	fields[escrowAdvertRef] = plutus.Constr(0, plutus.Bytes(ref.hash), plutus.Int(int64(ref.index)))
	fields[escrowCapability] = &data.ByteString{Inner: []byte(a.Capability)}
	fields[escrowPayment], fields[escrowBuyerBond], fields[escrowSupplierBond] = plutus.Int(a.Price), plutus.Int(a.BuyerBond), plutus.Int(a.SupplierBond)
	fields[escrowDeliverBy], fields[escrowPostedAt] = plutus.Int(deliver), plutus.Int(posted)
	none := plutus.Option(nil)
	fields[escrowSubmittedAt], fields[escrowReceiptHash], fields[escrowState] = none, none, plutus.Constr(escrowOpen)
	if identity {
		id, err := hex.DecodeString(a.AgentID)
		if err != nil || len(id) != 32 || a.AgentID != strings.ToLower(a.AgentID) {
			return nil, errors.New("escrow.agent_id: expected 32 bytes of lowercase hex")
		}
		fields[escrowAgentID] = &data.ByteString{Inner: id}
		fields[escrowRefund] = none
		if refundAddress != "" {
			address, err := plutus.Address(refundAddress)
			if err != nil {
				return nil, err
			}
			var datum plutus.Data
			if len(refundDatum) != 0 {
				datum, err = plutus.Decode(refundDatum)
				if err != nil {
					return nil, err
				}
				datum = data.Normalize(datum)
			}
			fields[escrowRefund] = plutus.Option(plutus.Constr(0, address, plutus.Option(datum)))
		}
	}
	return &data.Constr{Tag: new(big.Int), Fields: fields}, nil
}

// EscrowLockFloor returns the identity layout's minimum lock. Size the largest
// continuing datum (Submitted) in its widest encoding, not the Open output.
func EscrowLockFloor(openDatum []byte, economic int64) (int64, error) {
	d, err := plutus.Decode(openDatum)
	if err != nil {
		return 0, err
	}
	fields, err := plutus.Fields(d, 0, escrowRefund+1)
	if err != nil {
		return 0, err
	}
	return postLockFloor(fields, economic, true), nil
}

func postLockFloor(open []plutus.Data, economic int64, identity bool) int64 {
	var f [escrowRefund + 1]plutus.Data
	copy(f[:], open)
	f[escrowSubmittedAt], f[escrowReceiptHash] = plutus.Option(f[escrowDeliverBy]), plutus.Option(&data.ByteString{Inner: make([]byte, 32)})
	f[escrowState] = plutus.Constr(escrowSubmitted)
	datumBytes := postPlutusMaxSize(data.NewConstr(0, f[:len(open)]...), identity)
	coinBytes := 5
	if economic > math.MaxUint32 {
		coinBytes = 9
	}
	const overheadAndAddressBytes = 160 + 30 + 6 + 3
	const costPerByte = 4_310
	const safetyMargin = 50_000
	return max(economic, int64(overheadAndAddressBytes+coinBytes+datumBytes)*costPerByte+safetyMargin)
}

func postPlutusMaxSize(d plutus.Data, identity bool) int {
	frame := func(n int) int {
		if identity && n != 0 {
			return 2
		}
		return 1
	}
	switch v := d.(type) {
	case *data.Integer:
		return 9
	case *data.ByteString:
		n := len(v.Inner)
		header := 1
		if n >= 24 {
			header++
		}
		if n >= 256 {
			header++
		}
		if identity && n > 64 {
			header += (n+63)/64*2 + 2
		}
		return n + header
	case *data.Constr:
		n := 2 + frame(len(v.Fields))
		if !v.Tag.IsUint64() || v.Tag.Uint64() >= 7 {
			n++
		}
		for _, f := range v.Fields {
			n += postPlutusMaxSize(f, identity)
		}
		return n
	case *data.List:
		n := frame(len(v.Items))
		for _, item := range v.Items {
			n += postPlutusMaxSize(item, identity)
		}
		return n
	case *data.Map:
		n := frame(len(v.Pairs))
		for _, pair := range v.Pairs {
			n += postPlutusMaxSize(pair[0], identity) + postPlutusMaxSize(pair[1], identity)
		}
		return n
	default:
		panic("unexpected type in decoded Plutus datum")
	}
}

// The legacy contract's datum uses cbor-x framing, not Aiken framing.
func postAppendLegacyDatum(dst []byte, d plutus.Data) []byte {
	switch v := d.(type) {
	case *data.Integer:
		return appendLegacyDatumUint(dst, v.Inner.Uint64())
	case *data.ByteString:
		return appendLegacyDatumBytes(dst, v.Inner)
	case *data.Constr:
		dst = append(dst, 0xd8, 0x79+byte(v.Tag.Uint64()), 0x80+byte(len(v.Fields)))
		for _, f := range v.Fields {
			dst = postAppendLegacyDatum(dst, f)
		}
		return dst
	default:
		panic("unexpected field in legacy escrow datum")
	}
}
