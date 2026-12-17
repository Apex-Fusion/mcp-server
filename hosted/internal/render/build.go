package render

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
)

func ISO(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z") }
func AP3X(n int64) string {
	return fmt.Sprintf("%s AP3X (%d lovelace)", strings.TrimRight(strings.TrimRight(Units(n), "0"), "."), n)
}

const multiSignCopy = "Each key holder in the list signs in turn with vector_signer_sign { txCbor }, passing on the CBOR that the previous signer returned (the signer keeps the witnesses already present). Then broadcast with vector_submit_transaction { signedTxCbor } and confirm with vector_await_transaction { txHash }."

func BuildText(title string, facts [][2]string, b ledger.Build, from, until int64, signers ledger.Signers, extra map[string]any, note string) (string, error) {
	var md strings.Builder
	fmt.Fprintf(&md, "# %s (Unsigned, Not Submitted)\n\n", title)
	for _, fact := range facts {
		fmt.Fprintf(&md, "**%s:** %s\n", fact[0], fact[1])
	}
	fmt.Fprintf(&md, "**Valid:** %s to %s (every signature and the submit must happen before the end)\n**Estimated fee:** %s AP3X\n\n**Required signers** (%d):\n\n| key hash | signs as |\n|---|---|\n", ISO(from), ISO(until), Units(b.Fee), len(signers))
	for _, s := range signers {
		fmt.Fprintf(&md, "| `%s` | ", s.KeyHash)
		for i, r := range s.Roles {
			if i > 0 {
				md.WriteString("; ")
			}
			md.WriteString(Cell(r, 120))
		}
		md.WriteString(" |\n")
	}
	fmt.Fprintf(&md, "\n**Unsigned TX CBOR:**\n```\n%s\n```\n\n", b.CBOR)
	if note != "" {
		md.WriteString(note + "\n\n")
	}
	md.WriteString(multiSignCopy)
	if extra == nil {
		extra = make(map[string]any)
	}
	extra["tx_hash"] = b.Hash
	extra["fee"] = strconv.FormatInt(b.Fee, 10)
	extra["valid_from"] = from
	extra["valid_to"] = until
	extra["required_signers"] = signers
	return WithJSON(md.String(), extra)
}
