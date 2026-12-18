package cosign

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/delegation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const submitNow = "Every key that the transaction needs has signed. Broadcast it with vector_submit_transaction { signedTxCbor }, then confirm with vector_await_transaction { txHash }."
const multiSign = "Each key holder in the list signs in turn with vector_signer_sign { txCbor }, passing on the CBOR that the previous signer returned (the signer keeps the witnesses already present). Then broadcast with vector_submit_transaction { signedTxCbor } and confirm with vector_await_transaction { txHash }."

func isoOrRaw(ms int64) string {
	const dateLimit = 8_640_000_000_000_000
	if ms < -dateLimit || ms > dateLimit {
		return strconv.FormatInt(ms, 10)
	}
	if ms >= -62_167_219_200_000 && ms <= 253_402_300_799_999 {
		return render.ISO(ms)
	}
	t := time.UnixMilli(ms).UTC()
	return fmt.Sprintf("%+07d%s", t.Year(), t.Format("-01-02T15:04:05.000Z"))
}

func patterns(hexes []string) string {
	parts := delegation.PatternsOf(hexes)
	for i, text := range parts {
		parts[i] = render.Cell(text, 120)
	}
	return strings.Join(parts, ", ")
}

type coSigner struct {
	KeyHash   string `json:"key_hash"`
	PublicKey string `json:"public_key"`
}

type result struct {
	Delegation  string         `json:"delegation"`
	DelegateDID string         `json:"delegate_did"`
	DelegateKey string         `json:"delegate_key_hash"`
	AgentOrigin string         `json:"agent_origin"`
	CoSignedBy  coSigner       `json:"co_signed_by"`
	TxHash      string         `json:"tx_hash"`
	ValidFrom   int64          `json:"valid_from"`
	ValidTo     int64          `json:"valid_to"`
	SignedBy    []string       `json:"signed_by"`
	Required    ledger.Signers `json:"required_signers"`
	Missing     ledger.Signers `json:"missing_signers"`
	AllSigners  bool           `json:"all_signers_present"`
}

func resultText(p prepared, agent, host string, w common.VkeyWitness) (string, error) {
	d := p.grant
	key := d.DelegateKey
	required := make(ledger.Signers, 0, len(p.need)+len(p.wallet))
	for _, k := range p.need {
		required.Add(k, p.role(k))
	}
	for _, k := range p.wallet {
		required.Add(k, ledger.WalletRole)
	}
	missing := ledger.Signers{}
	for _, signer := range required {
		if signer.KeyHash != key && p.counts[signer.KeyHash] == 0 {
			missing = append(missing, signer)
		}
	}
	coSigned := p.wire.withWitness(w, len(p.signed))
	signed := append(p.signed, key)
	who := did(d.Delegator.ID)
	if d.Delegator.Type == "PrincipalKey" {
		who = "principal key " + d.Delegator.Hash
		if org := d.Delegator.Organisation; org != nil {
			text, ok := utf8Text(*org)
			if !ok {
				text = *org
			}
			who += " for " + render.Cell(text, 64)
		}
	}
	resources := "none (covers no resource)"
	if len(d.Resources) != 0 {
		resources = patterns(d.Resources)
	}
	var md strings.Builder
	fmt.Fprintf(&md, "# Delegation Co-Signed (Not Submitted)\n\n**Delegation:** %s\n**Delegator:** %s\n**Delegate:** %s, delegate key %s\n**Actions:** %s\n**Resources:** %s\n**Period:** %s to %s\n",
		p.id, who, agent, key, patterns(d.Actions), resources, isoOrRaw(d.NotBefore), isoOrRaw(d.NotAfter))
	if v := d.Value; v != nil {
		fmt.Fprintf(&md, "**Value limit:** %s AP3X per payment, %s AP3X per period of %d ms\n", render.Units(v.PerTx), render.Units(v.Total), v.PeriodMS)
	}
	fmt.Fprintf(&md, "**Co-signed by:** %s with its delegate key %s (answered at %s)\n**Valid:** %s to %s (every signature and the submit must happen before the end)\n**Signed so far** (%d): `",
		agent, key, host, isoOrRaw(p.lo), isoOrRaw(p.hi), len(signed))
	md.WriteString(strings.Join(signed, "`, `"))
	md.WriteString("`\n\n")
	done := len(missing) == 0
	next := submitNow
	if done {
		md.WriteString("**Still missing:** none of the keys that the transaction names.")
	} else {
		next = multiSign
		fmt.Fprintf(&md, "**Still missing** (%d):\n\n| key hash | signs as |\n|---|---|", len(missing))
		for _, signer := range missing {
			fmt.Fprintf(&md, "\n| `%s` | ", signer.KeyHash)
			for i, role := range signer.Roles {
				if i != 0 {
					md.WriteString("; ")
				}
				md.WriteString(render.Cell(role, 120))
			}
			md.WriteString(" |")
		}
	}
	fmt.Fprintf(&md, "\n\n**Co-signed TX CBOR:**\n```\n%s\n```\n\n%s", hex.EncodeToString(coSigned), next)
	return render.WithJSON(md.String(), result{
		Delegation: p.id, DelegateDID: agent, DelegateKey: key, AgentOrigin: host,
		CoSignedBy: coSigner{KeyHash: key, PublicKey: hex.EncodeToString(w.Vkey)}, TxHash: p.hash.String(), ValidFrom: p.lo, ValidTo: p.hi,
		SignedBy: signed, Required: required, Missing: missing, AllSigners: done,
	})
}
