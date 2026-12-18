package marketplace

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const (
	legacyAdvertHash      = "9929fa4eed8b66b30b8608e601ed2a4b7b413a2413dd13ab275594da"
	legacyAdvertAddress   = "addr1wxvjn7jwak9kdvctscywvq0d9f9hksf6ysfa6yatya2efksvgxwpa"
	legacyAdvertReference = "c8d84c6d67ec67a1efe5e9c6c06d53020e05d1bb96d1c55ecb1eb7d5010c4d54#1"
	identityAdvertRefEnv  = "VECTOR_IDENTITY_ADVERT_REF_UTXO"

	advertDepositFloor    = 2_000_000
	advertLegacyTextLimit = 64
	advertIdentityURLMax  = 256
	advertMinProcessingMS = 60_001
	advertMaxProcessingMS = 86_400_000
	advertMaxJobLovelace  = 10_000_000_000
	advertEarlyMS         = 60_000
	advertLegacyValidMS   = 300_000
	advertEmptyDetailHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	advertListingNote = "The builder refuses this. No contract checks it when the payment lands, but the agent could not claim the job as things stand, so the funds could stay locked until deliver_by."
)

func advertTextEncodingError(name string) error {
	return fmt.Errorf("%s is not text that UTF-8 carries unchanged (an unpaired surrogate, or a leading byte-order mark).", name)
}

func checkAdvertText(name, value string, required bool, limit int) error {
	if required && value == "" {
		return fmt.Errorf("%s must not be empty.", name)
	}
	if strings.ContainsFunc(value, func(r rune) bool {
		return r <= 0x1f || r == 0x7f || r == '\u2028' || r == '\u2029'
	}) {
		return fmt.Errorf("%s must not contain control characters or line breaks.", name)
	}
	if !utf8.ValidString(value) || strings.HasPrefix(value, advertBOM) {
		return advertTextEncodingError(name)
	}
	if len(value) > limit {
		if limit == advertLegacyTextLimit {
			return fmt.Errorf("%s is %d bytes as UTF-8; an advert field holds at most 64 (the marketplace writes each field as one bytestring, and the ledger refuses a longer one in a datum).", name, len(value))
		}
		return fmt.Errorf("%s is %d bytes as UTF-8; an identity-layout advert holds at most %d in it.", name, len(value), limit)
	}
	return nil
}

func advertURLHost(name, value string) (string, error) {
	u, err := outbound.SafeURL(value)
	switch {
	case err == nil:
		return u.Host, nil
	case errors.Is(err, outbound.ErrScheme):
		return "", fmt.Errorf("%s must be an https URL: the marketplace tools call https only.", name)
	case errors.Is(err, outbound.ErrCredentials):
		return "", fmt.Errorf("%s must not carry credentials.", name)
	case errors.Is(err, outbound.ErrPrivateAddress):
		return "", fmt.Errorf("%s points at a private or reserved address; buyers' calls to it would be refused.", name)
	default:
		return "", fmt.Errorf("%s is not a URL.", name)
	}
}

func checkAdvertTerms(a *Advert, legacy bool) (string, error) {
	urlLimit := advertIdentityURLMax
	if legacy {
		urlLimit = advertLegacyTextLimit
	}
	if err := checkAdvertText("capability_id", a.Capability, true, advertLegacyTextLimit); err != nil {
		return "", err
	}
	if FleetCapability(a.Capability) {
		return "", fmt.Errorf("capability_id %s is in a fleet namespace (llm.text.generate.*, llm.chat.*, ocr.page.extract.* or audio.synthesize.*), which these tools do not hire; name the capability outside those namespaces (for example research.summary.v1).", render.Cell(a.Capability, 80))
	}
	if err := checkAdvertText("model", a.Model, true, advertLegacyTextLimit); err != nil {
		return "", err
	}
	if err := checkAdvertText("endpoint_url", a.Endpoint, true, urlLimit); err != nil {
		return "", err
	}
	// The template appends /v1/job to the original URL text, not its parsed URL.
	switch {
	case strings.ContainsFunc(a.Endpoint, func(r rune) bool { return r == '\ufeff' || r != '\u0085' && unicode.IsSpace(r) }):
		return "", errors.New("endpoint_url must not contain whitespace: jobs are sent to <endpoint_url>/v1/job, and whitespace breaks that URL.")
	case strings.Contains(a.Endpoint, "?"):
		return "", errors.New("endpoint_url must not contain a query (?): jobs are sent to <endpoint_url>/v1/job, and the path would land inside the query.")
	case strings.Contains(a.Endpoint, "#"):
		return "", errors.New("endpoint_url must not contain a fragment (#): jobs are sent to <endpoint_url>/v1/job, and the path would land inside the fragment.")
	}
	host, err := advertURLHost("endpoint_url", a.Endpoint)
	if err != nil {
		return "", err
	}
	if err := checkAdvertText("detail_uri", a.DetailURI, false, urlLimit); err != nil {
		return "", err
	}
	if a.DetailURI != "" {
		if _, err := advertURLHost("detail_uri", a.DetailURI); err != nil {
			return "", err
		}
	}
	var detail [32]byte
	if len(a.DetailHash) != hex.EncodedLen(len(detail)) {
		return "", errors.New("detail_hash must be 64 hex characters (the sha256 of the bytes detail_uri serves).")
	}
	if _, err := hex.Decode(detail[:], []byte(a.DetailHash)); err != nil {
		return "", errors.New("detail_hash must be 64 hex characters (the sha256 of the bytes detail_uri serves).")
	}
	if a.MaxOutputTokens < 0 || a.MaxOutputTokens > advertMaxSafeInteger {
		return "", errors.New("max_output_tokens must be a whole number from 0.")
	}
	if a.MaxProcessingMS < advertMinProcessingMS || a.MaxProcessingMS > advertMaxSafeInteger {
		return "", errors.New("max_processing_ms must be a whole number from 60001: a supplier template needs at least its SERVICE_TIMEOUT_MS + 60000 ms (180000 with the default), so it cannot serve a shorter window.")
	}
	if a.MaxProcessingMS > advertMaxProcessingMS {
		return "", fmt.Errorf("max_processing_ms is %d, more than %d (24 h), the longest window vector_build_marketplace_post_escrow will hold a buyer's escrow for; it is milliseconds, check the unit.", a.MaxProcessingMS, advertMaxProcessingMS)
	}
	for _, f := range [...]struct {
		name   string
		amount int64
	}{
		{"price_lovelace", a.Price}, {"supplier_bond_lovelace", a.SupplierBond}, {"buyer_bond_lovelace", a.BuyerBond},
	} {
		if f.amount < 0 {
			return "", fmt.Errorf("%s must be a whole number of lovelace from 0.", f.name)
		}
		if f.amount > advertMaxSafeInteger {
			return "", fmt.Errorf("%s is more than %d lovelace; check the unit (1 AP3X is 1,000,000 lovelace).", f.name, advertMaxSafeInteger)
		}
	}
	if total := a.Price + a.SupplierBond + a.BuyerBond; total > advertMaxJobLovelace {
		return "", fmt.Errorf("price + both bonds is %d lovelace, above the 10000000000 lovelace (10,000 AP3X) value cap of an escrow (F-29): vector_build_marketplace_post_escrow would not hire this advert.", total)
	}
	a.DetailHash = strings.ToLower(a.DetailHash)
	return host, nil
}

func advertDetailHashFor(uri, hash string) (string, error) {
	if hash != "" {
		return hash, nil
	}
	if uri != "" {
		return "", errors.New("detail_hash is required with a detail_uri: pass the sha256 (64 hex) of the exact bytes detail_uri serves. This server does not fetch it; vector_marketplace_get_supplier checks the hash against the served bytes once the advert is posted.")
	}
	return advertEmptyDetailHash, nil
}

// CheckListing checks the live record over the entire validity window. The
// caller must also make the supplier a required signer in the advert build.
func CheckListing(ctx context.Context, c *provider.Client, d *deployment.Deployment, a Advert, what string, lo, hi int64) error {
	if d == nil {
		return errors.New(deployment.NotConfigured)
	}
	found, err := identity.Find(ctx, c, d, a.AgentID)
	if err != nil {
		return err
	}
	did := "did:vector:" + a.AgentID
	if found == nil {
		return fmt.Errorf("The agent %s of advert %s has no record in the identity registry, so the advert is not listed (Part 2 Section 6.2). %s", did, what, advertListingNote)
	}
	r := found.Record
	if r.Lineage.Type != "Root" {
		return fmt.Errorf("The agent %s of advert %s is a subagent; only an independent agent can take work (listing rule, Part 2 Section 6.2). %s", did, what, advertListingNote)
	}
	status, err := identity.Effective(r, nil, lo, hi)
	if err != nil {
		return err
	}
	if status != "Active" {
		return fmt.Errorf("The agent %s of advert %s is %s; only an Active agent can take work (listing rule, Part 2 Section 6.2). %s", did, what, status, advertListingNote)
	}
	if !identity.ActiveKey(r, a.Supplier, identity.PurposeTransaction) {
		return fmt.Errorf("The record of %s does not list the supplier key %s of advert %s with the transaction purpose, so the agent could not claim the job (listing rule, Part 2 Section 6.2). %s", did, a.Supplier, what, advertListingNote)
	}
	if !identity.HasCapability(r, hex.EncodeToString([]byte(a.Capability))) {
		return fmt.Errorf("The record of %s does not list the capability %s of advert %s, so the agent could not claim the job (listing rule, Part 2 Section 6.2). %s", did, render.Cell(a.Capability, 80), what, advertListingNote)
	}
	return nil
}
