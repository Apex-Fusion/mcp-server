package marketplace

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/blinklabs-io/plutigo/data"
	textunicode "golang.org/x/text/encoding/unicode"
)

const jobTemplateOnly = "this tool supports template-contract suppliers only in this release"

const (
	jobSendBudget    = 90 * time.Second
	jobClaimBudget   = 60 * time.Second
	jobPollBudget    = 20 * time.Second
	jobKeyBudget     = 20 * time.Second
	jobKoiosBudget   = 15 * time.Second
	jobRequestLimit  = 1_000_000
	jobResponseLimit = 1_000_000
	jobKeyLimit      = 64 << 10
)

type supplierCall func(context.Context, string, string, http.Header, []byte, int64, time.Duration) (int, []byte, error)

type jobRefusal func(string) error

func jobSpace(r rune) bool {
	return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r)
}

func jobTrim(s string) string { return strings.TrimFunc(s, jobSpace) }

func jobRef(text string) (escrowOutputRef, error) {
	if ref, err := parseAdvertRef(text); err == nil {
		return ref, nil
	}
	return escrowOutputRef{}, fmt.Errorf("Invalid out ref \"%s\": expected <64-hex txid>#<index>", jobUTF8(text))
}

func jobAdvertRef(d escrowDatum) escrowOutputRef {
	ref := d.constr.Fields[escrowAdvertRef].(*data.Constr).Fields
	return escrowOutputRef{
		hash:  hex.EncodeToString(ref[0].(*data.ByteString).Inner),
		index: uint32(ref[1].(*data.Integer).Inner.Uint64()),
	}
}

func jobDatumInt(d escrowDatum, field int) int64 {
	return d.constr.Fields[field].(*data.Integer).Inner.Int64()
}

func jobLayout(identity bool) string {
	if identity {
		return "identity"
	}
	return "legacy"
}

func jobNotPost(d escrowDatum) string {
	if d.state == escrowOpen {
		return ""
	}
	name := escrowStateNames[d.state]
	article := "a"
	if strings.ContainsRune("AEIOU", rune(name[0])) {
		article = "an"
	}
	return fmt.Sprintf("it is %s %s output, not the output its Post made: use the escrow ref the Post returned.", article, name)
}

// Provider errors already omit endpoints and response bodies. Translate its
// operation/status text to the legacy form and hide transport details.
func marketKoiosFailure(err error, route string) string {
	prefix := "Koios " + route
	message := err.Error()
	reason, ok := strings.CutPrefix(message, prefix+": ")
	if !ok {
		reason, ok = strings.CutPrefix(message, prefix+" answered ")
	}
	if !ok {
		return "Koios request failed (network error or timeout)"
	}
	status, _, _ := strings.Cut(strings.TrimPrefix(reason, "HTTP "), " ")
	if n, err := strconv.Atoi(status); err == nil && n >= 100 && n < 600 {
		return prefix + " answered " + status
	}
	switch reason {
	case "transaction not found", "transaction failed script validation", "response has no inputs", "duplicate transaction",
		"Koios returned a non-list response", "response was not valid JSON", "the answer timed out before it was read in full":
		return prefix + ": " + reason
	case "null response":
		return prefix + ": Koios returned a non-list response"
	case "invalid response":
		var mismatch *json.UnmarshalTypeError
		if errors.As(err, &mismatch) && mismatch.Field == "" {
			return prefix + ": Koios returned a non-list response"
		}
		return prefix + ": response was not valid JSON"
	case "could not read response":
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return prefix + ": the answer timed out before it was read in full"
		}
		return prefix + ": response was not valid JSON"
	default:
		return "Koios request failed (network error or timeout)"
	}
}

// The escrow, not the tool caller, selects the advert. A poll and the key
// lookup can use a retired or spent advert. Only a send carries a payload.
func (s jobService) supplierAdvert(ctx context.Context, posted escrowOutput, forSend bool, refuse jobRefusal) (Advert, error) {
	ref := jobAdvertRef(posted.datum).String()
	read, err := readAdvert(ctx, s.c, s.d, ref)
	if err != nil {
		var refusal *AdvertRefusal
		if errors.As(err, &refusal) {
			return Advert{}, refuse(refusal.Error())
		}
		return Advert{}, refuse(fmt.Sprintf("its advert %s could not be read (%s).", ref, marketKoiosFailure(err, "utxo_info")))
	}
	if read.Layout != jobLayout(posted.identity) {
		advertLayout, escrowLayout := "a legacy", "an identity-marketplace"
		if read.Layout == "identity" {
			advertLayout, escrowLayout = escrowLayout, advertLayout
		}
		return Advert{}, refuse(fmt.Sprintf("its advert %s is %s advert, and the escrow is %s one.", ref, advertLayout, escrowLayout))
	}
	if posted.identity && read.AgentID != posted.datum.fieldHex(escrowAgentID) {
		return Advert{}, refuse(fmt.Sprintf("its advert %s names another agent than the escrow.", ref))
	}
	if forSend {
		switch {
		case read.Status != "Active":
			return Advert{}, refuse(fmt.Sprintf("its advert %s is %s.", ref, read.Status))
		case read.Spent == nil:
			return Advert{}, refuse(fmt.Sprintf("Koios did not report whether its advert %s is spent.", ref))
		case *read.Spent:
			return Advert{}, refuse(fmt.Sprintf("its advert %s has been spent (its supplier retired or replaced it).", ref))
		}
	}
	u, err := url.Parse(jobTrim(read.Endpoint))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return Advert{}, refuse(fmt.Sprintf("the endpoint of its advert %s is not an https URL.", ref))
	}
	if FleetCapability(read.Capability) {
		return Advert{}, refuse(fmt.Sprintf("%s uses the fleet route; %s.", render.Cell(read.Capability, 80), jobTemplateOnly))
	}
	return read.Advert, nil
}

func supplierEndpoint(endpoint, path string) string {
	return strings.TrimRight(jobTrim(endpoint), "/") + path
}

func supplierHeaders(post bool) http.Header {
	h := http.Header{"Accept": {"application/json"}}
	if post {
		h.Set("Content-Type", "application/json")
	}
	return h
}

// The second result says whether a POST could have reached the supplier.
func supplierFailure(err error, limit int, budget time.Duration) (string, bool) {
	switch {
	case errors.Is(err, outbound.ErrTimeout), errors.Is(err, context.Canceled):
		return fmt.Sprintf("the supplier did not answer within %d s", budget.Round(time.Second)/time.Second), true
	case errors.Is(err, outbound.ErrPrivateAddress):
		return "the supplier host resolves to a private or reserved address, which is refused", false
	case errors.Is(err, outbound.ErrRedirect):
		return "the supplier answered with a redirect, which is not followed", false
	case errors.Is(err, outbound.ErrTooLarge):
		return fmt.Sprintf("the supplier's answer is over the %d byte limit", limit), true
	case errors.Is(err, outbound.ErrMalformedURL), errors.Is(err, outbound.ErrScheme), errors.Is(err, outbound.ErrCredentials), errors.Is(err, outbound.ErrNotResolved):
		return "the supplier URL was refused by the outbound-call policy", false
	default:
		return "the request to the supplier failed (network error)", true
	}
}

func supplierText(raw []byte) string {
	if !utf8.Valid(raw) {
		// The UTF-8 decoder replaces malformed sequences but keeps a BOM,
		// as Buffer.toString('utf8') does for a supplier response.
		raw, _ = textunicode.UTF8.NewDecoder().Bytes(raw)
	}
	return string(raw)
}

func supplierObject(text string) *jobObject {
	v, _ := parseJobJSON(text)
	obj, _ := v.(*jobObject)
	return obj
}

// JavaScript slices these supplier fields in UTF-16 code units. The Markdown
// view applies its own limit in runes, and the JSON block keeps this value.
func jobSliceUnits(s string, limit int) string {
	for i := 0; i < len(s); {
		if limit == 0 {
			return s[:i]
		}
		r, n := jobRune(s[i:])
		limit--
		if r > 0xffff {
			if limit == 0 {
				hi := 0xd800 + ((r - 0x10000) >> 10)
				return s[:i] + jobSurrogate(hi)
			}
			limit--
		}
		i += n
	}
	return s
}

func supplierStatus(obj *jobObject) string {
	if status, ok := obj.text("status"); ok {
		return jobSliceUnits(status, 100)
	}
	return "accepted"
}

func supplierSaid(status int, obj *jobObject) (reason, message string) {
	if why, ok := obj.text("reason"); ok {
		reason = jobSliceUnits(why, 100)
	} else {
		reason = "http_" + strconv.Itoa(status)
	}
	text, _ := obj.text("message")
	return reason, jobSliceUnits(text, 500)
}
