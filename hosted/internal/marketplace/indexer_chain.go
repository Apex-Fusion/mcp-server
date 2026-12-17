package marketplace

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const (
	advertLegacy   = "legacy"
	advertIdentity = "identity"
	koiosTimeout   = 15 * time.Second
)

// AdvertRefusal identifies an invalid reference or an output that is not an
// advert the caller can use. Provider failures are not advert refusals.
type AdvertRefusal struct{ message string }

func (e *AdvertRefusal) Error() string { return e.message }

func refuseAdvert(format string, args ...any) error {
	return &AdvertRefusal{message: fmt.Sprintf(format, args...)}
}

type advertRead struct {
	Advert
	Ref, Layout string
	Raw         []byte
	Spent       *bool
	Wide        advertWide
}

type koiosAdvertRow struct {
	koiosEscrowRef
	Address string `json:"address"`
	Spent   *bool  `json:"is_spent"`
	Inline  *struct {
		Bytes string `json:"bytes"`
	} `json:"inline_datum"`
}

var advertFieldError = regexp.MustCompile(`^advert\.\w+: `)

func parseAdvertRef(ref string) (escrowOutputRef, error) {
	trimmed := strings.TrimFunc(ref, func(r rune) bool {
		return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r)
	})
	hash, index, found := strings.Cut(trimmed, "#")
	if found {
		if n, err := strconv.ParseUint(index, 10, 32); err == nil {
			if parsed, ok := newEscrowOutputRef(hash, uint32(n)); ok {
				return parsed, nil
			}
		}
	}
	return escrowOutputRef{}, refuseAdvert("Invalid out ref %q: expected <64-hex txid>#<index>", ref)
}

// ReadAdvert authenticates the address and datum layout. It also reads spent
// outputs and does not attest to an advert's listing, provenance or status.
func ReadAdvert(ctx context.Context, c *provider.Client, d *deployment.Deployment, ref string) (Advert, error) {
	read, err := readAdvert(ctx, c, d, ref)
	if err != nil {
		return Advert{}, err
	}
	if err := read.Wide.checkRange(); err != nil {
		return Advert{}, refuseAdvert("UTxO %s does not hold an advert datum. %s.", read.Ref, err)
	}
	return read.Advert, nil
}

func readAdvert(ctx context.Context, c *provider.Client, d *deployment.Deployment, ref string) (advertRead, error) {
	parsed, err := parseAdvertRef(ref)
	if err != nil {
		return advertRead{}, err
	}
	canonical := parsed.String()
	rows, err := marketKoiosList[koiosAdvertRow](ctx, c, "utxo_info", map[string]any{
		"_utxo_refs": []string{canonical}, "_extended": true,
	})
	if err != nil {
		return advertRead{}, err
	}
	for _, row := range rows {
		if at, ok := row.ref(); !ok || at != parsed {
			continue
		}
		var layout string
		var fields int
		address := strings.ToLower(row.Address)
		switch {
		case address == legacyAdvertAddress:
			layout = advertLegacy
			fields = advertAgentID
		case d != nil && d.AdvertAddress != "" && address == d.AdvertAddress:
			layout = advertIdentity
			fields = advertAgentID + 1
		case d != nil:
			return advertRead{}, refuseAdvert("UTxO %s is not at the advert script address.", canonical)
		}

		var raw []byte
		var a Advert
		var wide advertWide
		var decodeErr error
		if row.Inline != nil && row.Inline.Bytes != "" {
			raw, decodeErr = hex.DecodeString(row.Inline.Bytes)
			if decodeErr == nil {
				a, wide, decodeErr = decodeAdvertLayout(raw, fields)
			}
		}
		if layout == "" {
			if decodeErr == nil && a.AgentID != "" {
				return advertRead{}, refuseAdvert("UTxO %s holds an identity-marketplace advert. %s", canonical, deployment.NotConfigured)
			}
			return advertRead{}, refuseAdvert("UTxO %s is not at the advert script address.", canonical)
		}
		if len(raw) > 0 && decodeErr == nil {
			return advertRead{Advert: a, Ref: canonical, Layout: layout, Raw: raw, Spent: row.Spent, Wide: wide}, nil
		}
		why := ""
		if decodeErr != nil && advertFieldError.MatchString(decodeErr.Error()) {
			why = " " + decodeErr.Error() + "."
		}
		return advertRead{}, refuseAdvert("UTxO %s does not hold an advert datum.%s", canonical, why)
	}
	return advertRead{}, refuseAdvert("No UTxO at %s.", canonical)
}

// ReadHireableAdvert is the first phase of a Post or a vault payment. Do not
// assume that Koios leaving is_spent out means the advert is unspent.
func ReadHireableAdvert(ctx context.Context, c *provider.Client, d *deployment.Deployment, ref string) (Advert, error) {
	read, err := readHireableAdvert(ctx, c, d, ref)
	return read.Advert, err
}

func readHireableAdvert(ctx context.Context, c *provider.Client, d *deployment.Deployment, ref string) (advertRead, error) {
	read, err := readAdvert(ctx, c, d, ref)
	if err != nil {
		var refusal *AdvertRefusal
		if errors.As(err, &refusal) {
			return advertRead{}, err
		}
		return advertRead{}, fmt.Errorf("Could not read advert %s: %w", strings.TrimSpace(ref), err)
	}
	if read.Spent == nil {
		return advertRead{}, refuseAdvert("Koios did not report whether advert %s is unspent; refusing to hire it.", read.Ref)
	}
	if *read.Spent {
		return advertRead{}, refuseAdvert("Advert %s has been spent (its supplier retired or replaced it); pick another advert.", read.Ref)
	}
	if !advertTextFieldsRoundTrip(read.Raw) {
		return advertRead{}, refuseAdvert("Advert %s has text fields that are not valid UTF-8, so the escrow could not carry its capability id faithfully; refusing to hire it.", read.Ref)
	}
	if reason := FleetAdvertRefusal(read.Ref, read.Capability); reason != "" {
		return advertRead{}, refuseAdvert("%s", reason)
	}
	if err := read.Wide.checkRange(); err != nil {
		return advertRead{}, refuseAdvert("UTxO %s does not hold an advert datum. %s.", read.Ref, err)
	}
	return read, nil
}

// ListedAdvert checks the ledger output and the indexer's listing. For a
// legacy advert it checks the creating transaction's supplier instead. The
// caller checks the on-chain listing rule over the actual validity window.
func ListedAdvert(ctx context.Context, c *provider.Client, d *deployment.Deployment, ref string) (Advert, error) {
	read, err := readHireableAdvert(ctx, c, d, ref)
	if err != nil {
		return Advert{}, err
	}
	if read.Layout == advertIdentity {
		err = AssertIndexerLists(ctx, c, read.Ref, read.AgentID)
	} else {
		err = AssertAdvertAuthor(ctx, c, read.Ref, read.Supplier)
	}
	if err != nil {
		return Advert{}, err
	}
	return read.Advert, nil
}

// ReadAdvertFromNode reads an unspent identity advert without asking Koios or
// the indexer. The ledger-decides vault path leaves listing to the ledger.
func ReadAdvertFromNode(ctx context.Context, c *provider.Client, d *deployment.Deployment, ref string) (Advert, error) {
	if d == nil {
		return Advert{}, refuseAdvert("%s", deployment.NotConfigured)
	}
	parsed, err := parseAdvertRef(ref)
	if err != nil {
		return Advert{}, err
	}
	canonical := parsed.String()
	rows, err := c.ByRef(ctx, []string{canonical})
	if err != nil {
		return Advert{}, err
	}
	for _, row := range rows {
		if row.Id.Index() != parsed.index || row.Id.Id().String() != parsed.hash {
			continue
		}
		address := row.Output.Address()
		if address.String() != d.AdvertAddress {
			return Advert{}, refuseAdvert("UTxO %s is not at the advert address of the identity marketplace, so it is no advert that a vault can pay.", canonical)
		}
		datum := row.Output.Datum()
		if datum == nil || len(datum.Cbor()) == 0 {
			return Advert{}, refuseAdvert("The advert %s has no inline datum.", canonical)
		}
		raw := datum.Cbor()
		a, wide, err := decodeAdvertLayout(raw, advertAgentID+1)
		if err == nil {
			err = wide.checkRange()
		}
		if err != nil {
			return Advert{}, refuseAdvert("UTxO %s holds no identity-marketplace advert datum (%s).", canonical, err)
		}
		if !advertTextFieldsRoundTrip(raw) {
			return Advert{}, refuseAdvert("Advert %s has text fields that are not valid UTF-8, so the escrow could not carry its capability id faithfully.", canonical)
		}
		return a, nil
	}
	return Advert{}, refuseAdvert("The node has no unspent output %s: the advert was spent (its supplier retired or replaced it), or it is not confirmed yet.", canonical)
}

// FleetCapability identifies namespaces whose suppliers do not serve the
// template-contract job route in this release.
func FleetCapability(capability string) bool {
	return strings.HasPrefix(capability, "llm.text.generate.") || strings.HasPrefix(capability, "llm.chat.") ||
		strings.HasPrefix(capability, "ocr.page.extract.") || strings.HasPrefix(capability, "audio.synthesize.")
}

func FleetAdvertRefusal(ref, capability string) string {
	if !FleetCapability(capability) {
		return ""
	}
	return fmt.Sprintf("Advert %s serves %s, a fleet capability (llm.text.generate.*, llm.chat.*, ocr.page.extract.* or audio.synthesize.*). vector_marketplace_send_job serves template-contract suppliers only in this release, so the job could never be sent and the lock would wait for a Reclaim after deliver_by. Pick a template-contract supplier. The builder refuses this advert; no contract rule is involved.", ref, render.Cell(capability, 80))
}

// AssertAdvertAuthor proves that the supplier key funded the legacy advert's
// creation. Naming the key in a datum alone does not prove authorship.
func AssertAdvertAuthor(ctx context.Context, c *provider.Client, ref, supplier string) error {
	parsed, err := parseAdvertRef(ref)
	if err != nil {
		return err
	}
	creds, err := TxInputCreds(ctx, c, parsed.hash)
	if err != nil {
		return fmt.Errorf("Could not check who created advert %s: %w", parsed, err)
	}
	if !slices.Contains(creds, supplier) {
		return fmt.Errorf("Advert %s was not created by its supplier key: no input of the transaction that created it belongs to %s. Refusing to hire it. This is a rule of the builder, not of a contract.", parsed, supplier)
	}
	return nil
}

// TxInputCreds returns the input payment credentials of a confirmed transaction.
// Missing input details are a provider error, not a negative proof.
func TxInputCreds(ctx context.Context, c *provider.Client, txHash string) ([]string, error) {
	txHash = strings.ToLower(txHash)
	type txRow struct {
		Hash          string          `json:"tx_hash"`
		Inputs        json.RawMessage `json:"inputs"`
		ValidContract *bool           `json:"valid_contract"`
	}
	rows, err := marketKoiosList[txRow](ctx, c, "tx_info", map[string]any{
		"_tx_hashes": []string{txHash}, "_inputs": true, "_assets": true,
	})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if !strings.EqualFold(row.Hash, txHash) {
			continue
		}
		if row.ValidContract != nil && !*row.ValidContract {
			return nil, errors.New("Koios tx_info: transaction failed script validation")
		}
		var inputs []struct {
			Payment struct {
				Cred json.RawMessage `json:"cred"`
			} `json:"payment_addr"`
		}
		if json.Unmarshal(row.Inputs, &inputs) != nil || len(inputs) == 0 {
			return nil, errors.New("Koios tx_info: response has no inputs")
		}
		creds := make([]string, 0, len(inputs))
		for _, input := range inputs {
			var cred *string
			if json.Unmarshal(input.Payment.Cred, &cred) == nil && cred != nil {
				creds = append(creds, strings.ToLower(*cred))
			}
		}
		return creds, nil
	}
	return nil, errors.New("Koios tx_info: transaction not found")
}

func marketKoiosList[T any](ctx context.Context, c *provider.Client, route string, body any) ([]T, error) {
	ctx, cancel := context.WithTimeout(ctx, koiosTimeout)
	defer cancel()
	var rows []T
	err := c.Koios(ctx, route, body, &rows)
	if err == nil {
		return rows, nil
	}
	op := "Koios " + route
	message := err.Error()
	var wrongType *json.UnmarshalTypeError
	if message == op+": null response" || errors.As(err, &wrongType) && wrongType.Field == "" && wrongType.Type.Kind() == reflect.Slice {
		return nil, fmt.Errorf("%s: Koios returned a non-list response", op)
	}
	if status, ok := strings.CutPrefix(message, op+": HTTP "); ok {
		return nil, fmt.Errorf("%s answered %s", op, status)
	}
	if indexerTimedOut(err) {
		if message == op+": could not read response" {
			return nil, fmt.Errorf("%s: the answer timed out before it was read in full", op)
		}
		return nil, fmt.Errorf("%s: request timed out", op)
	}
	if message == op+": invalid response" || message == op+": could not read response" {
		return nil, fmt.Errorf("%s: response was not valid JSON", op)
	}
	return nil, err
}
