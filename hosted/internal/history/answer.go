package history

import (
	"fmt"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

func refusedText(detail string) (string, error) {
	return render.WithJSON("# Signature Check Refused\n\nThe tool did not check the signature. "+render.Cell(detail, 300)+".", struct {
		Verdict string `json:"verdict"`
		Valid   bool   `json:"valid"`
		Reason  string `json:"reason"`
		Detail  string `json:"detail"`
	}{Verdict: "not_checked", Reason: "input_refused", Detail: detail})
}

func or(text *string, fallback string) string {
	if text == nil {
		return fallback
	}
	return *text
}

func keyText(r *result) string {
	form := "a public key"
	switch r.Key.Form {
	case "verification_method":
		form = "a verification method id"
	case "key_hash":
		form = "a key hash"
	}
	text := "`#" + r.Key.Hash + "` (given as " + form + ")"
	if r.listedPublicKey != nil {
		text += ", Ed25519 public key in the document `" + *r.listedPublicKey + "`"
	}
	return text
}

func versionText(r *result) string {
	if !r.Asked {
		return "not known: the gateway was not asked"
	}
	first := r.Checks[versionCheck].Result
	if first == "fail" {
		return "none: the gateway has no confirmed version of the DID at that time"
	}
	v := r.Version
	if v == nil || (first != "pass" && v.ID == nil) {
		return "not known: the gateway gave no version that the tool can use"
	}
	text := "version " + or(v.ID, "not given")
	if v.Created != nil {
		text += "; created " + *v.Created
	}
	const notGiven = "not given: the gateway did not give it"
	text += "; updated " + or(v.Updated, notGiven) + "; next update " + or(v.NextUpdate, notGiven)
	if v.NextID != nil {
		text += "; next version " + *v.NextID
	}
	return text
}

func stateText(effective, why *string) string {
	text := or(effective, "not given by the gateway")
	if effective != nil && why != nil {
		text += " (" + *why + ")"
	}
	return text
}

func statusText(s *statusFacts) string {
	if s == nil {
		return "not given by the gateway"
	}
	text := stateText(s.Effective, s.EffectiveReason)
	if s.Effective != nil && s.Status != nil && *s.Status != *s.Effective {
		text += ", record status " + *s.Status
	}
	return text
}

func nowText(n nowFacts) string {
	text := stateText(n.Effective, n.EffectiveReason) + "."
	if n.Deactivated {
		text += " The DID is deactivated now."
	}
	if n.Details != nil {
		var facts [3]string
		parts := facts[:0]
		if n.Details.Status != nil {
			parts = append(parts, "record status "+*n.Details.Status)
		}
		if n.Details.Reason != nil {
			parts = append(parts, "reason "+*n.Details.Reason)
		}
		if n.Details.At != nil {
			parts = append(parts, "at "+*n.Details.At)
		}
		if len(parts) != 0 {
			text += " The record says: " + strings.Join(parts, ", ") + "."
		}
	} else if n.Deactivated && n.DetailsRead == "not_available" {
		text += " The gateway did not give the revocation details. vector_resolve_did { did } shows them."
	}
	if n.InvalidFrom != nil {
		text += " Invalid-from time: " + *n.InvalidFrom + ". A signature that was made before it stays valid. A signature at or after it is invalid."
	}
	return text
}

func tipsText(tip tipFacts) string {
	if tip.Gateway == nil && tip.Node == nil {
		return ""
	}
	known := func(height *int64) string {
		if height == nil {
			return "not known"
		}
		return fmt.Sprintf("block %d", *height)
	}
	text := "gateway " + known(tip.Gateway) + ", node " + known(tip.Node)
	if tip.Gateway != nil && tip.Node != nil {
		if lag := *tip.Node - *tip.Gateway; lag > 0 {
			return text + fmt.Sprintf(" (the gateway is %d blocks behind)", lag)
		}
		return text + " (the gateway is not behind)"
	}
	return text
}

func answerText(r *result) (string, error) {
	title := strings.ToUpper(strings.ReplaceAll(r.Verdict, "_", " "))
	gateway := "not asked: the time is too recent"
	if r.Asked {
		gateway = "no answer that the tool can read"
		if r.HTTPStatus != nil {
			document := "no"
			if r.hasDocument {
				document = "yes"
			}
			gateway = fmt.Sprintf("HTTP %d, DID document: %s", *r.HTTPStatus, document)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# Signature Check at a Time: %s\n\n**Result:** %s. %s\n", title, title, r.Summary)
	fmt.Fprintf(&b, "**DID:** %s\n**Time (the claim of the caller):** %s\n**Purpose:** %s\n**Key:** %s\n", r.DID, r.At, r.Purpose, keyText(r))
	fmt.Fprintf(&b, "**Message:** %d bytes, SHA-256 `%s`\n**Gateway answer:** %s\n", r.Message.Bytes, r.Message.SHA256, gateway)
	if tips := tipsText(r.Tips); tips != "" {
		fmt.Fprintf(&b, "**Ledger tips:** %s\n", tips)
	}
	fmt.Fprintf(&b, "**Version used:** %s\n**Status in that version:** %s\n**Status now:** %s", versionText(r), statusText(r.StatusAtTime), nowText(r.Now))
	b.WriteString("\n\n| Check | Result | Facts |\n|---|---|---|")
	for _, row := range &r.Checks {
		fmt.Fprintf(&b, "\n| %s | %s | %s |", row.Label, strings.Replace(row.Result, "_", " ", 1), render.Cell(row.Detail, 300))
	}
	if r.hasDocument {
		b.WriteString("\n\n**Keys that this version lists:**")
		if len(r.ListedKeys) == 0 {
			b.WriteString(" none (the DID document has no verification method)")
		}
		for _, key := range r.ListedKeys {
			purpose := "no purpose"
			if len(key.Purposes) != 0 {
				purpose = strings.Join(key.Purposes, ", ")
			}
			fmt.Fprintf(&b, "\n- `%s`: %s, %s", key.ID, key.Type, purpose)
			if key.Given {
				b.WriteString(" (the key that you gave)")
			}
		}
		if r.MoreKeys > 0 {
			fmt.Fprintf(&b, "\n- and %d more", r.MoreKeys)
		}
	}
	b.WriteString("\n\n")
	b.WriteString(timeClaimNote)
	return render.WithJSON(b.String(), r)
}
