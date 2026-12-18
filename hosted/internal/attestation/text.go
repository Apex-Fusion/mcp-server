package attestation

import (
	"encoding/hex"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

func amountText(amount int64) string { return strconv.FormatInt(amount, 10) }

func ada(lovelace string) string {
	amount, _ := strconv.ParseFloat(lovelace, 64)
	amount /= 1_000_000
	switch {
	case math.IsInf(amount, 1):
		return "Infinity AP3X"
	case amount >= 1e21:
		return strconv.FormatFloat(amount, 'g', -1, 64) + " AP3X"
	default:
		return strconv.FormatFloat(amount, 'f', 6, 64) + " AP3X"
	}
}

func quoted(s string) string { return "`" + s + "`" }

func nullString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func issuerDIDOf(a datum) *string {
	if a.IssuerID == "" {
		return nil
	}
	return new(did(a.IssuerID))
}

func textOf(value string) (string, bool) {
	bytes, err := hex.DecodeString(value)
	if err != nil || !utf8.Valid(bytes) {
		return "", false
	}
	return string(bytes), true
}

func cleanText(value string, limit int) *string {
	if text, ok := textOf(value); ok {
		return new(render.Cell(text, limit))
	}
	return nil
}

func shownText(value string, limit int) string {
	if text, ok := textOf(value); ok {
		return render.Cell(text, limit)
	}
	return render.Cell("0x"+value, limit)
}

func typeText(a datum) string {
	text := fmt.Sprintf("%s (%d)", typeName(a.Type), a.Type)
	if a.Solicited {
		text += ", solicited by the subject"
	}
	return text
}

func linkTexts(links []link, backticks bool) string {
	var text strings.Builder
	for i, link := range links {
		if i > 0 {
			text.WriteString(", ")
		}
		text.WriteString(relationName(link.Rel))
		text.WriteByte(' ')
		if backticks {
			text.WriteByte('`')
		}
		text.WriteString(link.Target)
		if backticks {
			text.WriteByte('`')
		}
	}
	return text.String()
}

func attestText(address, id, seed, issuerHash string, a datum, result ledger.Build, b build, signers ledger.Signers, index int, amount int64, message []byte) (string, error) {
	issuerText := fmt.Sprintf("%s, key %s", did(a.IssuerID), issuerHash)
	if a.IssuerID == "" {
		issuerText = fmt.Sprintf("unregistered key %s (%s)", issuerHash, didKey(a.Issuer))
	}
	facts := [][2]string{
		{"Attestation", fmt.Sprintf("%s (from the seed %s: if that output is spent first, build again for a new identifier)", id, seed)},
		{"Subject", did(a.Subject)}, {"Issuer", issuerText}, {"Type", typeText(a)}, {"Digest", a.Digest},
		{"Valid", isoOr(a.ValidFrom, "from issue") + " to " + isoOr(a.ValidUntil, "no end date")},
	}
	if a.Locator != nil {
		text, ok := textOf(*a.Locator)
		if !ok {
			text = *a.Locator
		}
		facts = append(facts, [2]string{"Locator", render.Cell(text, 256)})
	}
	if len(a.Links) != 0 {
		facts = append(facts, [2]string{"Links", linkTexts(a.Links, false)})
	}
	envelope := "none"
	if a.EnvelopeSig != "" {
		envelope = "signed: envelope_sig verifies over the Sig_structure below"
	}
	facts = append(facts,
		[2]string{"Attestation output", fmt.Sprintf("#%d at %s, deposit %s", index, address, ada(amountText(amount)))},
		[2]string{"Issued at", fmt.Sprintf("%s (%d): the end of the validity window", iso(a.IssuedAt), a.IssuedAt)},
		[2]string{"Envelope", envelope},
	)
	sigHex := hex.EncodeToString(message)
	note := fmt.Sprintf("**Envelope Sig_structure** (COSE, Part 2 Section 4.2) for issued_at %d:\n```\n%s\n```\n", a.IssuedAt, sigHex)
	if a.EnvelopeSig == "" {
		note += fmt.Sprintf("To add an envelope signature, the issuer signs these bytes with its Ed25519 key, then builds again with issued_at %d and envelope_sig (128 hex) before %s. Without one, sign and submit this transaction as it is.", a.IssuedAt, iso(a.IssuedAt))
	} else {
		note += "The attestation carries this envelope signature."
	}
	if a.Type == 4 || a.Type == 5 {
		note += "\n\n" + saltedDigestRule
	}
	return render.BuildText("Attestation Built", facts, result, b.lo, b.hi, signers, map[string]any{
		"attestation": id, "seed": seed, "subject_did": did(a.Subject), "issuer_key_hash": issuerHash, "issuer_did": issuerDIDOf(a),
		"att_type": typeName(a.Type), "att_type_code": a.Type, "issued_at": a.IssuedAt, "attestation_output_index": index,
		"deposit_lovelace": amountText(amount), "sig_structure": sigHex, "envelope_signed": a.EnvelopeSig != "",
	}, note)
}

func keptFacts(address, id, action string, k keptPlan, index int, amount int64) [][2]string {
	return [][2]string{
		{"Attestation", id}, {"Subject", did(k.next.Subject)}, {"Action", action + ": " + render.Cell(k.summary, 400)},
		{"Attestation output", fmt.Sprintf("#%d at %s, %s", index, address, ada(amountText(amount)))},
	}
}

func attestationFacts(v view, at int64) string {
	a := v.a
	var status string
	switch stateAt(a, at) {
	case "revoked":
		status = fmt.Sprintf("revoked at %s with reason %s", iso(a.Revoked.At), a.Revoked.Reason)
	case "expired":
		status = "active, but past valid_until at " + iso(at)
	case "not_yet_valid":
		if a.ValidFrom != nil && at < *a.ValidFrom {
			status = "active, but before valid_from at " + iso(at)
		} else {
			status = "active, but more than one hour before issued_at at " + iso(at) + ", so it did not exist yet"
		}
	default:
		status = "active at " + iso(at)
	}
	var facts strings.Builder
	add := func(k, v string) {
		if facts.Len() != 0 {
			facts.WriteByte('\n')
		}
		fmt.Fprintf(&facts, "**%s:** %s", k, v)
	}
	add("Status", status)
	add("Output", fmt.Sprintf("%s at the attestation address, %s deposit", quoted(v.ref), ada(v.lovelace)))
	add("Subject", did(a.Subject))
	issuerHash := quoted(identity.KeyHash(a.Issuer))
	if a.IssuerID == "" {
		add("Issuer", fmt.Sprintf("unregistered key %s (%s)", issuerHash, didKey(a.Issuer)))
	} else {
		add("Issuer", fmt.Sprintf("%s, key %s", did(a.IssuerID), issuerHash))
	}
	add("Type", typeText(a))
	add("Digest", quoted(a.Digest))
	if a.Format != nil {
		add("Format", fmt.Sprintf("CoAP Content-Format %d", *a.Format))
	}
	if a.Profile != "" {
		add("Profile", quoted(a.Profile))
	}
	if a.Locator != nil {
		add("Locator", shownText(*a.Locator, 256))
	}
	add("Issued at", iso(a.IssuedAt)+" (the end of the validity window of its transaction; it can lie after the block time)")
	add("Valid", fmt.Sprintf("%s to %s; never before %s, one hour before issued_at (the attestation did not exist earlier)",
		isoOr(a.ValidFrom, "no start date"), isoOr(a.ValidUntil, "no end date"), iso(a.IssuedAt-maxRange)))
	if a.EnvelopeSig == "" {
		add("Envelope", "none")
	} else {
		add("Envelope", "carries an envelope signature (vector_check_attestation verifies it)")
	}
	if a.Contested != nil {
		add("Contested", fmt.Sprintf("the subject replied: %s (SHA-256 %s)", shownText(a.Contested.URI, 256), quoted(a.Contested.SHA256)))
	}
	if len(a.Links) != 0 {
		add("Links", linkTexts(a.Links, true))
	}
	add("Deposit withdrawable from", isoOr(withdrawableFrom(a), "not until it is revoked (it has no valid_until)"))
	return facts.String()
}

type contestJSON struct {
	URI    *string `json:"uri"`
	URIHex string  `json:"uri_hex"`
	SHA256 string  `json:"sha256"`
}

type linkJSON struct {
	Rel    string `json:"rel"`
	Code   int64  `json:"rel_code"`
	Target string `json:"target"`
}

type details struct {
	Attestation      string       `json:"attestation"`
	Ref              string       `json:"output_ref"`
	Lovelace         string       `json:"lovelace"`
	Subject          string       `json:"subject"`
	SubjectDID       string       `json:"subject_did"`
	Issuer           string       `json:"issuer_key"`
	IssuerHash       string       `json:"issuer_key_hash"`
	IssuerID         *string      `json:"issuer_id"`
	IssuerDID        *string      `json:"issuer_did"`
	Type             string       `json:"att_type"`
	TypeCode         int64        `json:"att_type_code"`
	Format           *int64       `json:"format"`
	Profile          *string      `json:"profile"`
	Digest           string       `json:"digest"`
	Locator          *string      `json:"locator"`
	LocatorHex       *string      `json:"locator_hex"`
	EnvelopeSig      *string      `json:"envelope_sig"`
	IssuedAt         int64        `json:"issued_at"`
	ValidFrom        *int64       `json:"valid_from"`
	ValidUntil       *int64       `json:"valid_until"`
	Solicited        bool         `json:"solicited"`
	Status           string       `json:"status"`
	RevokedAt        *int64       `json:"revoked_at"`
	RevokeReason     any          `json:"revoke_reason"`
	State            string       `json:"state"`
	At               int64        `json:"at"`
	Contested        *contestJSON `json:"contested"`
	Links            []linkJSON   `json:"links"`
	WithdrawableFrom *int64       `json:"withdrawable_from"`
}

func attestationJSON(v view, at int64) details {
	a := v.a
	d := details{
		Attestation: v.id, Ref: v.ref, Lovelace: v.lovelace,
		Subject: a.Subject, SubjectDID: did(a.Subject), Issuer: a.Issuer, IssuerHash: identity.KeyHash(a.Issuer),
		IssuerID: nullString(a.IssuerID), IssuerDID: issuerDIDOf(a), Type: typeName(a.Type), TypeCode: a.Type,
		Format: a.Format, Profile: nullString(a.Profile), Digest: a.Digest, LocatorHex: a.Locator, EnvelopeSig: nullString(a.EnvelopeSig),
		IssuedAt: a.IssuedAt, ValidFrom: a.ValidFrom, ValidUntil: a.ValidUntil, Solicited: a.Solicited,
		Status: "active", State: stateAt(a, at), At: at, Links: make([]linkJSON, len(a.Links)), WithdrawableFrom: withdrawableFrom(a),
	}
	if a.Locator != nil {
		d.Locator = cleanText(*a.Locator, 256)
	}
	if a.Revoked != nil {
		d.Status, d.RevokedAt = "revoked", &a.Revoked.At
		r := a.Revoked.Reason
		if r.IsInt64() && r.Int64() >= -maxSafe && r.Int64() <= maxSafe {
			d.RevokeReason = r.Int64()
		} else {
			d.RevokeReason = r.String()
		}
	}
	if a.Contested != nil {
		d.Contested = &contestJSON{cleanText(a.Contested.URI, 256), a.Contested.URI, a.Contested.SHA256}
	}
	for i, l := range a.Links {
		d.Links[i] = linkJSON{relationName(l.Rel), l.Rel, l.Target}
	}
	return d
}

func checkTable(out *strings.Builder, header string, lines []line) {
	fmt.Fprintf(out, "| %s | Result | Facts |\n|---|---|---|", header)
	for _, line := range lines {
		fmt.Fprintf(out, "\n| %s | %s | %s |", render.Cell(line.Label, 200), strings.Replace(line.Result, "_", " ", 1), render.Cell(line.Detail, 300))
	}
}
