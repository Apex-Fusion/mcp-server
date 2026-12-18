package attestation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const (
	fundsTip   = "The wallet needs about 1 AP3X for the fee and one pure AP3X output of at least 5 AP3X as collateral"
	profileTip = "vector_get_agent_profile { agent_id } shows a record, its controller and its keys with their purposes"
	envTip     = "The server needs the identity deployment values (VECTOR_IDENTITY_*) and a node and Koios that it can reach"
	retryTip   = "The node or Koios may be unreachable; retry in a minute"
	pagingNote = "Each call reads the set again, so a set that changes between two calls can repeat a row or skip one at a page boundary."
	readBudget = 30 * time.Second
)

var errReadBudget = errors.New("The call ran for 30 s and stopped: the node or Koios answers too slowly, or the read needs too many requests. Retry in a minute. A list can ask for fewer rows (limit).")

type family struct {
	c *provider.Client
	d *deployment.Deployment
}

// integerArg accepts all JSON encodings of an integer that the TS schema accepts
// (for example 2.0 and 2e0, not just 2). The server checks each input schema first.
type integerArg int64

func (n *integerArg) UnmarshalJSON(raw []byte) error {
	value, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || math.Trunc(value) != value || value < -maxSafe || value > maxSafe {
		return errors.New("expected a whole number within the safe integer range")
	}
	*n = integerArg(value)
	return nil
}

type buildArgs struct {
	Change  string     `json:"changeAddress"`
	Minutes integerArg `json:"valid_minutes"`
}

type linkArgs struct {
	Rel    string `json:"rel"`
	Target string `json:"target"`
}

type attestArgs struct {
	buildArgs
	Subject     string      `json:"subject"`
	Issuer      string      `json:"issuer"`
	IssuerDID   string      `json:"issuer_did"`
	Type        string      `json:"att_type"`
	Digest      string      `json:"digest"`
	Format      *integerArg `json:"format"`
	Profile     string      `json:"profile"`
	Locator     *string     `json:"locator"`
	ValidFrom   *integerArg `json:"valid_from"`
	ValidUntil  *integerArg `json:"valid_until"`
	Solicited   bool        `json:"solicited"`
	Links       []linkArgs  `json:"links"`
	Deposit     *float64    `json:"deposit"`
	IssuedAt    *integerArg `json:"issued_at"`
	EnvelopeSig string      `json:"envelope_sig"`
}

type spendArgs struct {
	buildArgs
	ID string `json:"attestation"`
}

type revokeArgs struct {
	spendArgs
	By     string     `json:"by"`
	Reason integerArg `json:"reason"`
}

type contestArgs struct {
	spendArgs
	URI    string `json:"uri"`
	SHA256 string `json:"sha256"`
}

type withdrawArgs struct {
	spendArgs
	By string `json:"by"`
}

type getArgs struct {
	ID string `json:"attestation"`
}

type checkArgs struct {
	getArgs
	Time    *integerArg `json:"time"`
	Type    string      `json:"expected_type"`
	Subject string      `json:"expected_subject"`
	Issuer  string      `json:"expected_issuer"`
	Digest  string      `json:"expected_digest"`
}

type listArgs struct {
	Type    string      `json:"att_type"`
	Subject string      `json:"subject"`
	Issuer  string      `json:"issuer"`
	Offset  integerArg  `json:"offset"`
	Limit   *integerArg `json:"limit"`
}

// Register adds the keyless builders and read tools of Part 2 Section 4.
func Register(tools map[string]server.Handler, c *provider.Client, d *deployment.Deployment) {
	f := family{c, d}
	tools["vector_build_attestation_attest"] = tool(d, f.attest, 0, "build attestation", profileTip,
		"A registered issuer must be Active and list the issuer key with the assertion purpose; an unregistered issuer leaves out issuer_did",
		"The wallet needs the deposit (5 AP3X) plus about 1 AP3X for the fee, and one pure AP3X output of at least 5 AP3X as collateral")
	tools["vector_build_attestation_revoke"] = tool(d, f.revoke, 0, "build attestation revocation", profileTip, fundsTip)
	tools["vector_build_attestation_contest"] = tool(d, f.contest, 0, "build attestation contest", profileTip, fundsTip)
	tools["vector_build_attestation_withdraw"] = tool(d, f.withdraw, 0, "build attestation withdrawal",
		"An active attestation without valid_until must be revoked first (vector_build_attestation_revoke); withdrawal follows 90 days later", fundsTip)
	tools["vector_get_attestation"] = tool(d, f.get, readBudget, "read the attestation", envTip, retryTip)
	tools["vector_check_attestation"] = tool(d, f.check, readBudget, "check the attestation", envTip, retryTip)
	tools["vector_list_attestations"] = tool(d, f.listTool, readBudget, "list attestations", envTip, retryTip,
		"If 5,000 or more attestation outputs name the subject or the issuer, read one attestation with vector_get_attestation")
}

func tool[T any](d *deployment.Deployment, run func(context.Context, T) (string, error), budget time.Duration, action string, tips ...string) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		if d == nil {
			return render.Failure(action, errors.New(deployment.NotConfigured), tips...), nil
		}
		var args T
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		if budget != 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeoutCause(ctx, budget, errReadBudget)
			defer cancel()
		}
		text, err := run(ctx, args)
		if context.Cause(ctx) == errReadBudget {
			err = errReadBudget
		}
		if err != nil {
			return render.Failure(action, err, tips...), nil
		}
		return text, nil
	}
}

func (f family) get(ctx context.Context, in getArgs) (string, error) {
	id := strings.ToLower(in.ID)
	v, err := f.find(ctx, id, true)
	if err != nil {
		return "", err
	}
	if v == nil {
		md := fmt.Sprintf("# Attestation Not Found\n\nNo output at %s holds the attestation token %s. The attestation does not exist, it was withdrawn, or it is not confirmed yet.", f.d.AttestationAddress, id)
		return render.WithJSON(md, struct {
			Attestation string `json:"attestation"`
			Found       bool   `json:"found"`
		}{Attestation: id})
	}
	at := time.Now().UnixMilli()
	return render.WithJSON("# Attestation "+id+"\n\n"+attestationFacts(v.view, at), struct {
		Found bool `json:"found"`
		details
	}{true, attestationJSON(v.view, at)})
}

func (f family) check(ctx context.Context, in checkArgs) (string, error) {
	id := strings.ToLower(in.ID)
	var at int64
	if in.Time != nil {
		at = int64(*in.Time)
	} else {
		at = time.Now().UnixMilli()
	}
	var err error
	e := expectations{digest: in.Digest}
	if in.Type != "" {
		e.attType = new(typeCode(in.Type))
	}
	if in.Issuer != "" {
		e.issuer, err = parseIssuer(in.Issuer)
		if err != nil {
			return "", err
		}
	}
	if in.Subject != "" {
		e.subject, err = ledger.Identifier(in.Subject)
		if err != nil {
			return "", err
		}
	}
	v, err := f.find(ctx, id, true)
	if err != nil {
		return "", err
	}
	conditions, err := f.conditions(ctx, id, v, at)
	if err != nil {
		return "", err
	}
	expect := expectationLines(v, e)
	badRule, badExpect := failures(conditions), failures(expect)
	valid := badRule+badExpect == 0
	var md strings.Builder
	verdict := "not valid"
	if valid {
		verdict = "valid"
	}
	fmt.Fprintf(&md, "# Attestation Check: %s\n\nAttestation %s, checked at %s", verdict, quoted(id), iso(at))
	if in.Time == nil {
		md.WriteString(" (now)")
	}
	md.WriteByte('.')
	if unmet := badRule + badExpect; unmet == 1 {
		md.WriteString(" 1 check fails.")
	} else if unmet > 1 {
		fmt.Fprintf(&md, " %d checks fail.", unmet)
	}
	md.WriteString("\n\n## Validity rule (Part 2 Section 4.3): ")
	if badRule != 0 {
		md.WriteString("not ")
	}
	md.WriteString("met\n\n")
	checkTable(&md, "Condition", conditions)
	if len(expect) != 0 {
		md.WriteString("\n\n## Expectations: ")
		if badExpect != 0 {
			md.WriteString("not ")
		}
		md.WriteString("met\n\n")
		checkTable(&md, "Expectation", expect)
	}
	var info *details
	if v != nil {
		md.WriteString("\n\n## Attestation\n\n")
		md.WriteString(attestationFacts(v.view, at))
		info = new(attestationJSON(v.view, at))
	}
	return render.WithJSON(md.String(), struct {
		Attestation  string   `json:"attestation"`
		Found        bool     `json:"found"`
		At           int64    `json:"at"`
		Valid        bool     `json:"valid"`
		RuleValid    bool     `json:"rule_valid"`
		Conditions   []line   `json:"conditions"`
		Expectations []line   `json:"expectations"`
		Details      *details `json:"details"`
	}{id, v != nil, at, valid, badRule == 0, conditions, expect, info})
}

func (f family) listTool(ctx context.Context, in listArgs) (string, error) {
	at := time.Now().UnixMilli()
	q := listQuery{offset: int(in.Offset), limit: defaultPage}
	var err error
	if in.Limit != nil {
		q.limit = int(*in.Limit)
	}
	if in.Subject != "" {
		q.subject, err = ledger.Identifier(in.Subject)
		if err != nil {
			return "", err
		}
	}
	if in.Issuer != "" {
		q.issuer, err = parseIssuer(in.Issuer)
		if err != nil {
			return "", err
		}
	}
	if in.Type != "" {
		q.attType = new(typeCode(in.Type))
	}
	page, err := f.list(ctx, q)
	if err != nil {
		return "", err
	}
	var filtered []string
	if q.subject != "" {
		filtered = append(filtered, "subject "+did(q.subject))
	}
	if q.issuer != nil {
		filtered = append(filtered, "issuer "+render.Cell(in.Issuer, 80))
	}
	if q.attType != nil {
		filtered = append(filtered, "type "+in.Type)
	}
	asked := strings.Join(filtered, ", ")
	var md strings.Builder
	shown := make([]details, len(page.items))
	switch {
	case page.total != nil && *page.total == 0:
		fmt.Fprintf(&md, "# Attestations\n\nNo attestation matches (%s).", asked)
	case len(page.items) == 0:
		fmt.Fprintf(&md, "# Attestations\n\nNo rows at offset %d", q.offset)
		if page.total != nil {
			fmt.Fprintf(&md, ": %d in total (%s)", *page.total, asked)
		}
		md.WriteByte('.')
	default:
		fmt.Fprintf(&md, "# Attestations (%d to %d", q.offset+1, q.offset+len(page.items))
		if page.total != nil {
			fmt.Fprintf(&md, " of %d", *page.total)
		}
		md.WriteString(")\n\n")
		if q.named() {
			fmt.Fprintf(&md, "Matching: %s. Newest first.", asked)
		} else {
			md.WriteString("Every attestation, in the order of its output reference (not newest first).")
		}
		md.WriteString(" The rows are as Koios lists them: vector_get_attestation and vector_check_attestation confirm one attestation on the node.\n")
		for i, v := range page.items {
			a := v.a
			shown[i] = attestationJSON(v, at)
			issuer := did(a.IssuerID)
			if a.IssuerID == "" {
				issuer = "key " + quoted(identity.KeyHash(a.Issuer))
			}
			fmt.Fprintf(&md, "\n%d. %s: %s (%d), %s\n   - Subject: %s\n   - Issuer: %s\n   - Issued: %s; valid until %s; output %s",
				q.offset+i+1, quoted(v.id), shown[i].Type, a.Type, strings.ReplaceAll(shown[i].State, "_", " "),
				did(a.Subject), issuer, iso(a.IssuedAt), isoOr(a.ValidUntil, "no end date"), quoted(v.ref))
		}
	}
	if page.next != nil {
		fmt.Fprintf(&md, "\n\nMore rows follow: call again with offset %d. %s", *page.next, pagingNote)
	}
	return render.WithJSON(md.String(), struct {
		Total        *int      `json:"total"`
		Offset       int       `json:"offset"`
		Limit        int       `json:"limit"`
		Next         *int      `json:"next_offset"`
		At           int64     `json:"at"`
		Attestations []details `json:"attestations"`
	}{page.total, q.offset, q.limit, page.next, at, shown})
}
