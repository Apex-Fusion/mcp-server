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
		!slices.Equal(tx.Refunds, []Refund{{keyA, 0, true}, {keyB, 1, false}, {keyC, 2, false}}) {
		t.Fatalf("wrong withdrawals or refunds: %+v, %+v", tx.Withdrawals, tx.Refunds)
	}
	if tx.Deposits.Sign() != 0 || tx.UnknownDeposit || tx.Donation != 0 || tx.TotalCollateral != nil {
		t.Fatalf("refunds and collateral return are not explicit debits: %+v", tx)
	}
}

func TestDecodeSpendAmounts(t *testing.T) {
	const maxCoin = "1bffffffffffffffff"
	credential := func(fill string) string { return "8200581c" + strings.Repeat(fill, 28) }
	pool := "581c" + strings.Repeat("b0", 28)
	account := "581de1" + strings.Repeat("b1", 28)
	anchor := "8263612e625820" + strings.Repeat("b2", 32)
	certs := "04d9010286" +
		"8307" + credential("a1") + maxCoin +
		"840b" + credential("a2") + pool + "01" +
		"840c" + credential("a3") + "810202" +
		"850d" + credential("a4") + pool + "810304" +
		"8410" + credential("a5") + "08f6" +
		"8304" + pool + "1864" // Pool retirement carries an epoch, not a deposit.
	proposals := "14d9010282" + "84" + maxCoin + account + "8106" + anchor +
		"8401" + account + "8106" + anchor
	collateral := "0d81" + inputWire("cc", "00")
	wire := func(extra ...string) string {
		return "84" + bodyWire("82"+fixtureAddress+"01", "01", extra...) + "a0f5f6"
	}

	tx, err := Decode(wire(certs, collateral, "11"+maxCoin, proposals, "161bfffffffffffffffe"))
	if err != nil {
		t.Fatal(err)
	}
	// Two maximum uint64 amounts plus 1, 2, 4, 8 and 1.
	if tx.Deposits.String() != "36893488147419103246" || tx.UnknownDeposit ||
		tx.TotalCollateral == nil || *tx.TotalCollateral != math.MaxUint64 || tx.Donation != math.MaxUint64-1 {
		t.Fatalf("wrong spend amounts: %+v", tx)
	}

	tx, err = Decode(wire("04818200"+credential("a1"), collateral, "1100"))
	if err != nil {
		t.Fatal(err)
	}
	if !tx.UnknownDeposit || tx.Deposits.Sign() != 0 || tx.TotalCollateral == nil || *tx.TotalCollateral != 0 {
		t.Fatalf("wrong legacy deposit or zero collateral: %+v", tx)
	}
}

func TestDecodePoolCollections(t *testing.T) {
	hash := strings.Repeat("ab", 28)
	params := "03581c" + hash + "5820" + strings.Repeat("cd", 32) + "0102d81e820001581de1" + hash
	owners := "81581c" + hash
	relays := "84" +
		"8400f644c0000201f6" + // IPv4 without a port.
		"840019fffff65020010db8000000000000000000000001" + // IPv6 with a port.
		"8301f663612e62" + // A single hostname without a port.
		"820263632e64"
	metadataHash := "5820" + strings.Repeat("ef", 32)
	for _, test := range []struct {
		name, cert string
		accept     bool
	}{
		{"empty owner and relay collections", "8a" + params + "d901028080f6", true},
		{"relay options and metadata", "8a" + params + owners + relays + "82636d2e65" + metadataHash, true},
		{"missing owners", "89" + params + relays + "f6", false},
		{"null owners", "8a" + params + "f6" + relays + "f6", false},
		{"null owner entry", "8a" + params + "81f6" + relays + "f6", false},
		{"missing relays", "89" + params + owners + "f6", false},
		{"null relays", "8a" + params + owners + "f6f6", false},
		{"null relay entry", "8a" + params + owners + "81f6f6", false},
		{"null required hostname", "8a" + params + owners + "818202f6f6", false},
		{"null metadata URL", "8a" + params + owners + "8082f6" + metadataHash, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			tx, err := Decode("84" + bodyWire("82"+fixtureAddress+"01", "01", "0481"+test.cert) + "a0f5f6")
			if !test.accept {
				if err == nil {
					t.Fatal("decoded an invalid pool registration")
				}
			} else if err != nil || !tx.UnknownDeposit || tx.Deposits.Sign() != 0 {
				t.Fatalf("pool registration must have an implicit deposit: %+v, %v", tx, err)
			}
		})
	}
}

func TestDecodeInputIndexBound(t *testing.T) {
	wire := func(input, collateral, reference string) string {
		return "84a500d9010281" + inputWire("aa", input) + "018002010d81" +
			inputWire("cc", collateral) + "12d9010281" + inputWire("bb", reference) + "a0f5f6"
	}
	atLimit := [3]string{"19ffff", "1a0000ffff", "19ffff"}
	tx, err := Decode(wire(atLimit[0], atLimit[1], atLimit[2]))
	if err != nil || !slices.Equal(tx.Inputs, []Input{{strings.Repeat("aa", 32), math.MaxUint16}}) ||
		!slices.Equal(tx.Collateral, []Input{{strings.Repeat("cc", 32), math.MaxUint16}}) {
		t.Fatalf("index 65535: %+v, %v", tx, err)
	}
	for i, name := range []string{"spend", "collateral", "reference"} {
		t.Run(name, func(t *testing.T) {
			indexes := atLimit
			indexes[i] = "1a00010000"
			if _, err := Decode(wire(indexes[0], indexes[1], indexes[2])); err == nil {
				t.Fatal("decoded input index 65536")
			}
		})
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
	genesisDelegation := "04818405581c" + strings.Repeat("ab", 28) + "581c" + strings.Repeat("cd", 28) +
		"5820" + strings.Repeat("ef", 32)
	proposal := account + "810682605820" + strings.Repeat("ab", 32)
	for _, test := range []struct{ name, wire string }{
		{"trailing item", valid + "00"},
		{"truncated envelope", strings.TrimSuffix(valid, "f6")},
		{"huge declared length", "9bffffffffffffffff"},
		{"duplicate unsigned body key", withBody(out, "01", "180200")},
		{"removed body field 6", withBody(out, "01", "0682a000")},
		{"reserved body field 10", withBody(out, "01", "0a00")},
		{"reserved body field 12", withBody(out, "01", "0c00")},
		{"genesis key delegation", withBody(out, "01", genesisDelegation)},
		{"instantaneous rewards", withBody(out, "01", "04818206820001")},
		{"empty certificates", withBody(out, "01", "0480")},
		{"empty withdrawals", withBody(out, "01", "05a0")},
		{"empty mint", withBody(out, "01", "09a0")},
		{"empty collateral inputs", withBody(out, "01", "0d9fff")},
		{"empty required signers", withBody(out, "01", "0ed9010280")},
		{"empty reference inputs", withBody(out, "01", "1280")},
		{"empty proposals", withBody(out, "01", "14d901029fff")},
		{"missing registration deposit", withBody(out, "01", "04818207"+keyCredential)},
		{"negative DRep deposit", withBody(out, "01", "04818410"+keyCredential+"20f6")},
		{"null proposal deposit", withBody(out, "01", "148184f6"+proposal)},
		{"tagged oversized proposal deposit", withBody(out, "01", "148184c249010000000000000000"+proposal)},
		{"negative total collateral", withBody(out, "01", "1120")},
		{"zero donation", withBody(out, "01", "1600")},
		{"tagged donation", withBody(out, "01", "16c24101")},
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
		{"empty vkey set", "84" + body + "a100d9010280f5f6"},
		{"empty datum set", "84" + body + "a10480f5f6"},
		{"empty legacy redeemer list", "84" + body + "a10580f5f6"},
		{"empty modern redeemer map", "84" + body + "a105a0f5f6"},
		{"duplicate modern redeemer pointers", "84" + body + "a105a28201008241018201028218011800824102820304f5f6"},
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
	redeemers := "05a2820100824101820102820101824102820304"
	legacyRedeemers := "059f84010041018201029f180118004102820304ffff"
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
		{"keeps duplicate legacy redeemer pointers", "a3" + datums + legacyRedeemers + plutus,
			"a400d9010281" + ours + datums + legacyRedeemers + plutus, 1},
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
