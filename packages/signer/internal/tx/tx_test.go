package tx

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/blake2b"
)

// The output address from the original signer's unsigned fixture.
const (
	fixtureAddress = "581d71ab1aad52c4774e5da9f2c0fa1a4d07220a0bdd57ee3dce9be860dac6"
	fixtureBech32  = "addr1wx434t2jc3m5uhdf7tq05xjdqu3q5z7a2lhrmn5mapsd43srh7ll8"
)

func inputWire(hashByte, index string) string {
	return "825820" + strings.Repeat(hashByte, 32) + index
}

func bodyWire(output, fee string, extra ...string) string {
	return fmt.Sprintf("%02x", 0xa3+len(extra)) + "00d9010281" + inputWire("aa", "00") +
		"0181" + output + "02" + fee + strings.Join(extra, "")
}

func TestDecodeAccounting(t *testing.T) {
	keyA, keyB, keyC := strings.Repeat("a1", 28), strings.Repeat("b2", 28), strings.Repeat("c3", 28)
	policy := "a1581c" + strings.Repeat("de", 28) + "a2"
	longName := "5818" + strings.Repeat("ab", 24)
	maxCoin := "1bffffffffffffffff"
	mint := "09" + policy + "4020" + longName + "1b7fffffffffffffff"
	move := "a200" + fixtureAddress + "0182" + maxCoin + policy + "4001" + longName + maxCoin
	certs := "04d9010284" + "82018200581c" + keyA + "83088200581c" + keyB + "01" +
		"83118200581c" + keyC + "02" + "83118201581c" + keyA + "03"
	withdrawals := "05a2581de1" + keyA + maxCoin + "581df1" + keyB + "01"
	collateral := "0dd9010281" + inputWire("cc", "05")
	returned := "1082" + fixtureAddress + "04"
	wire := "84" + bodyWire(move, maxCoin, certs, withdrawals, mint, collateral, returned) + "a0f4f6"

	tx, err := Decode(strings.ToUpper(wire))
	if err != nil {
		t.Fatal(err)
	}
	if tx.Fee != math.MaxUint64 || tx.Minted != 2 || !slices.Equal(tx.Outputs, []Output{{fixtureBech32, math.MaxUint64, 2}}) {
		t.Fatalf("wrong fee, mint or outputs: %v, %v, %+v", tx.Fee, tx.Minted, tx.Outputs)
	}
	if !slices.Equal(tx.Inputs, []Input{{strings.Repeat("aa", 32), 0}}) ||
		!slices.Equal(tx.Collateral, []Input{{strings.Repeat("cc", 32), 5}}) ||
		tx.CollateralReturn == nil || *tx.CollateralReturn != (Output{fixtureBech32, 4, 0}) {
		t.Fatalf("wrong input, collateral or return: %+v, %+v, %+v", tx.Inputs, tx.Collateral, tx.CollateralReturn)
	}
	if !slices.Equal(tx.Withdrawals, []Withdrawal{{keyA, math.MaxUint64}, {"", 1}}) ||
		!slices.Equal(tx.RefundKeys, []string{keyA, keyB, keyC}) {
		t.Fatalf("wrong withdrawals or refund keys: %+v, %+v", tx.Withdrawals, tx.RefundKeys)
	}
}

func TestDecodeRejectsUnaccountableFields(t *testing.T) {
	out := "82" + fixtureAddress + "01"
	body := bodyWire(out, "01")
	valid := "84" + body + "a0f5f6"
	if tx, err := Decode(valid); err != nil || tx.Fee != 1 || !slices.Equal(tx.Outputs, []Output{{fixtureBech32, 1, 0}}) {
		t.Fatalf("control transaction: %+v, %v", tx, err)
	}
	withBody := func(output, fee string, extra ...string) string {
		return "84" + bodyWire(output, fee, extra...) + "a0f5f6"
	}
	policy := "a1581c" + strings.Repeat("de", 28)
	account := "581de1" + strings.Repeat("ab", 28)
	keyCredential := "8200581c" + strings.Repeat("ab", 28)
	for _, test := range []struct{ name, wire string }{
		{"trailing item", valid + "00"},
		{"truncated envelope", strings.TrimSuffix(valid, "f6")},
		{"huge declared length", "9bffffffffffffffff"},
		{"duplicate unsigned body key", withBody(out, "01", "180200")},
		{"duplicate output amount", withBody("a300"+fixtureAddress+"0101180100", "01")},
		{"null fee", withBody(out, "f6")},
		{"tagged fee", withBody(out, "c24101")},
		{"negative fee", withBody(out, "20")},
		{"boolean output amount", withBody("82"+fixtureAddress+"f5", "01")},
		{"address with trailer", withBody("82581e"+fixtureAddress[4:]+"aa01", "01")},
		{"address with invalid network", withBody("82581d72"+fixtureAddress[6:]+"01", "01")},
		{"negative collateral index", withBody(out, "01", "0d81"+inputWire("cc", "20"))},
		{"collateral return missing amount", withBody(out, "01", "10a100"+fixtureAddress)},
		{"negative output asset quantity", withBody("82"+fixtureAddress+"8201"+policy+"a14020", "01")},
		{"duplicate mint asset name", withBody(out, "01", "09"+policy+"a24001580020")},
		{"mint quantity overflow", withBody(out, "01", "09"+policy+"a1401b8000000000000000")},
		{"withdrawal from payment address", withBody(out, "01", "05a1"+fixtureAddress+"01")},
		{"duplicate reward account", withBody(out, "01", "05a2"+account+"01"+account+"02")},
		{"null withdrawal quantity", withBody(out, "01", "05a1"+account+"f6")},
		{"null stake refund amount", withBody(out, "01", "04818308"+keyCredential+"f6")},
		{"short DRep refund credential", withBody(out, "01", "048183118200410001")},
		{"duplicate vkey field", "84" + body + "a20080180080f5f6"},
		{"unsupported set tag", "84" + body + "a100d9010380f5f6"},
		{"negative execution units", "84" + body + "a105a1820100824101820120f5f6"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := Decode(test.wire); err == nil {
				t.Fatal("decoded a transaction with an invalid field")
			}
		})
	}
}

func TestDecodeDepthIncludesChunkedInlineDatum(t *testing.T) {
	wire := func(payload string) string {
		wrapper := fmt.Sprintf("5f41%s58%02x%sff", payload[:2], len(payload)/2-1, payload[2:])
		out := "a300" + fixtureAddress + "0101028201d818" + wrapper
		return "84" + bodyWire(out, "01") + "a0f5f6"
	}
	atLimit := strings.Repeat("81", 58) + "00"
	if tx, err := Decode(wire(atLimit)); err != nil || !slices.Equal(tx.Outputs, []Output{{fixtureBech32, 1, 0}}) {
		t.Fatalf("datum at 64 levels: %+v, %v", tx, err)
	}
	if _, err := Decode(wire("81" + atLimit)); !errors.Is(err, errDepth) {
		t.Fatalf("datum at 65 levels: %v", err)
	}
	if _, err := Decode(wire(atLimit + "00")); !errors.Is(err, errTrailing) {
		t.Fatalf("datum with a trailing item: %v", err)
	}
}

func TestWithWitnessRetainsRawBytesAndOrder(t *testing.T) {
	// The body has an indefinite map and a nonminimal fee integer.
	body := "bf0080018182" + fixtureAddress + "01021801ff"
	aux := "d90103a100a11902a2626f6b"
	datums := "04d9010281d8799f1842ff"
	redeemers := "05a1820100824101820102"
	plutus := "07d901028141aa"
	own := strings.Repeat("21", 32)
	ours := "825820" + own + "5840" + strings.Repeat("05", 64)
	old1 := "9f5820" + strings.Repeat("20", 32) + "5840" + strings.Repeat("01", 64) + "ff"
	old2 := "82590020" + strings.Repeat("22", 32) + "5840" + strings.Repeat("02", 64)
	stale := "825820" + own + "5840" + strings.Repeat("03", 64)
	for _, test := range []struct {
		name, input, output string
		count               int
	}{
		{"adds field zero first", "a3" + datums + redeemers + plutus, "a400d9010281" + ours + datums + redeemers + plutus, 1},
		{"replaces only own witnesses", "bf" + plutus + "18009f" + old1 + stale + old2 + stale + "ff" + redeemers + datums + "ff",
			"bf" + plutus + "1800d9010283" + old1 + ours + old2 + redeemers + datums + "ff", 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := Decode("9f" + body + test.input + "f4" + aux + "ff")
			if err != nil {
				t.Fatal(err)
			}
			key := bytes.Repeat([]byte{0x21}, 32)
			sig := bytes.Repeat([]byte{0x05}, 64)
			got, err := tx.WithWitness(key, sig)
			if want := "84" + body + test.output + "f4" + aux; err != nil || got != want {
				t.Fatalf("signed transaction = %s, %v; want %s", got, err, want)
			}
			bodyBytes, _ := hex.DecodeString(body)
			signed, err := Decode(got)
			if err != nil || signed.Hash != blake2b.Sum256(bodyBytes) || len(signed.WitnessKeys) != test.count {
				t.Fatalf("signed body hash or witness count does not match: %+v, %v", signed, err)
			}
			if again, err := signed.WithWitness(key, sig); err != nil || again != got {
				t.Fatalf("sign again changed the CBOR: %s, %v", again, err)
			}
		})
	}
}
