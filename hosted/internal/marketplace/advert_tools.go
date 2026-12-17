package marketplace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strconv"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const (
	advertRuntimeNote = "**Supplier runtime:** once this confirms, set your supplier runtime's ADVERT_REF to this advert_ref and restart it: the supplier template serves only the advert ADVERT_REF names (after a Retire and a new Post, ADVERT_REF must change to the new ref)."
	advertRetiredNote = "**Supplier runtime:** after this confirms, the supplier runtime's ADVERT_REF names a consumed advert; to list the supplier again, post a new advert with vector_build_marketplace_advert_post and set ADVERT_REF to the new advert_ref."
	advertURLRules    = "endpoint_url and detail_uri must be https URLs, and endpoint_url has no whitespace, query or fragment"
)

var advertBuildTips = []string{
	"The agent record must list the supplier key with the transaction purpose and the capability (vector_build_identity_update), be independent (no parent) and be Active",
	"The supplier key must sign: pass the transaction to its holder after the wallet (vector_signer_sign)",
	"capability_id and model hold at most 64 bytes of UTF-8 each, endpoint_url and detail_uri at most 256; " + advertURLRules,
	"The wallet needs the deposit plus about 1 AP3X for the fee; an update also needs one pure output of at least 5 AP3X as collateral",
}

// RegisterAdverts adds the legacy Post and the identity Post, Update and
// Retire builders. Retire dispatches to either deployed layout.
func RegisterAdverts(tools map[string]server.Handler, c *provider.Client, d *deployment.Deployment) {
	tools["vector_build_marketplace_advert_post"] = advertHandler("build advert post", advertBuildTips, func(ctx context.Context, in advertPostInput, now int64) (string, error) {
		r, err := buildIdentityAdvertPost(ctx, c, d, in, now)
		if err != nil {
			return "", err
		}
		return r.text("Advert Post Built", d.AdvertAddress, advertRuntimeNote)
	})
	tools["vector_build_marketplace_advert_update"] = advertHandler("build advert update", advertBuildTips, func(ctx context.Context, in advertUpdateInput, now int64) (string, error) {
		r, err := buildIdentityAdvertUpdate(ctx, c, d, in, now)
		if err != nil {
			return "", err
		}
		return r.text("Advert Update Built", d.AdvertAddress, advertRuntimeNote)
	})
	tools["vector_build_marketplace_advert_retire"] = advertHandler("build advert retirement", []string{
		"Only the key the advert names as its supplier can retire it; for a legacy-layout advert, pass that key's wallet as changeAddress",
		"The supplier key must sign: for an identity-layout advert built from another wallet, pass the transaction to its holder after the wallet (vector_signer_sign)",
		"The wallet needs one pure output of at least 5 AP3X as collateral",
	}, func(ctx context.Context, in advertRetireInput, now int64) (string, error) {
		r, err := buildAdvertRetirement(ctx, c, d, in, now)
		if err != nil {
			return "", err
		}
		return r.text("Advert Retirement Built", "", advertRetiredNote)
	})
	tools["vector_build_marketplace_post_advert"] = advertHandler("build advert post", []string{
		"capability_id, model, endpoint_url and detail_uri each hold at most 64 bytes of UTF-8; " + advertURLRules,
		"The wallet needs the deposit (at least 2 units) plus about 1 unit for fees, and one pure 5-unit output kept as collateral",
	}, func(ctx context.Context, in advertLegacyPostInput, now int64) (string, error) {
		r, err := buildLegacyAdvertPost(ctx, c, in, now)
		if err != nil {
			return "", err
		}
		return r.legacyPostText()
	})
}

func advertHandler[T any](action string, tips []string, build func(context.Context, T, int64) (string, error)) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var in T
		if err := json.Unmarshal(raw, &in); err != nil {
			return "", err
		}
		text, err := build(ctx, in, time.Now().UnixMilli())
		if errors.Is(err, errLegacyAdvertClosed) {
			return "Failed to build advert post: " + legacyAdvertRefusal, nil
		}
		if err != nil {
			return render.Failure(action, err, tips...), nil
		}
		return text, nil
	}
}

func (r advertBuild) text(title, address, note string) (string, error) {
	a := r.advert
	layout, layoutText, agent, did := "legacy", "legacy (the advert names no agent)", "none", ""
	if a.AgentID != "" {
		did = "did:vector:" + a.AgentID
		layout, layoutText, agent = "identity", "identity (the advert names its agent)", did+" (the advert's agent)"
	}
	facts := [][2]string{{"Layout", layoutText}, {"Agent", agent}}
	if r.spentRef != "" {
		label := "Replaces"
		if r.paidTo != "" {
			label = "Retires"
		}
		facts = append(facts, [2]string{label, "`" + r.spentRef + "`"})
	}
	detailURI := "no detail URI"
	if a.DetailURI != "" {
		detailURI = render.Cell(a.DetailURI, 200)
	}
	facts = append(facts,
		[2]string{"Supplier key hash", "`" + a.Supplier + "`"},
		[2]string{"Capability", fmt.Sprintf("`%s` · model %s", render.Cell(a.Capability, 80), render.Cell(a.Model, 80))},
		[2]string{"Price", fmt.Sprintf("%s AP3X · bonds: supplier %s, buyer %s", advertAmountText(a.Price, r.wide.Price), advertAmountText(a.SupplierBond, r.wide.SupplierBond), advertAmountText(a.BuyerBond, r.wide.BuyerBond))},
		[2]string{"Processing window", fmt.Sprintf("%d ms · max output tokens %d", a.MaxProcessingMS, a.MaxOutputTokens)},
		[2]string{"Endpoint", render.Cell(a.Endpoint, 200)},
		[2]string{"Detail", fmt.Sprintf("%s · detail hash `%s`", detailURI, render.Cell(a.DetailHash, 80))},
		[2]string{"Status", a.Status},
	)
	if r.paidTo == "" {
		facts = append(facts, [2]string{"Advert output", fmt.Sprintf("%s at %s, deposit %s AP3X", r.ref, address, render.Units(r.deposit))})
	} else {
		facts = append(facts, [2]string{"Deposit back", fmt.Sprintf("%s AP3X to %s", render.Units(r.deposit), r.paidTo)})
	}
	return render.BuildText(title, facts, r.built, r.from, r.until, r.signers, map[string]any{
		"layout": layout, "advert_ref": advertStringOrNull(r.ref), "spent_ref": advertStringOrNull(r.spentRef),
		"did": advertStringOrNull(did), "agent_id": advertStringOrNull(a.AgentID), "supplier_pkh": a.Supplier,
		"capability_id": a.Capability, "status": a.Status, "advertised_at": advertTimeJSON(a.AdvertisedAt, r.wide.AdvertisedAt),
		"detail_hash": a.DetailHash, "deposit_lovelace": strconv.FormatInt(r.deposit, 10), "paid_to": advertStringOrNull(r.paidTo),
	}, note)
}

func advertStringOrNull(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func advertTimeJSON(at int64, wide *big.Int) any {
	if wide == nil {
		if at < -advertMaxSafeInteger || at > advertMaxSafeInteger {
			return float64(at)
		}
		return at
	}
	v, _ := wide.Float64()
	if math.IsInf(v, 0) {
		return nil
	}
	return v
}

func advertAmountText(amount int64, wide *big.Int) string {
	if wide == nil {
		return render.Units(amount)
	}
	v, _ := wide.Float64()
	v /= 1_000_000
	switch {
	case math.IsInf(v, 1):
		return "Infinity"
	case math.IsInf(v, -1):
		return "-Infinity"
	case math.Abs(v) >= 1e21:
		return strconv.FormatFloat(v, 'g', -1, 64)
	default:
		return strconv.FormatFloat(v, 'f', 6, 64)
	}
}

func (r advertBuild) legacyPostText() (string, error) {
	a := r.advert
	warning, kept := "", "yes"
	if !r.collateralKept {
		warning = "\n**Warning:** no pure 5-unit output was kept aside; a supplier needs one as collateral to Claim, Submit and Retire, so make sure the wallet still has one afterwards (the change of this Post counts if it is a pure output of at least 5 units)."
		kept = "no"
	}
	detail, source := "(none)", "as given"
	if a.DetailURI != "" {
		detail = "`" + render.Cell(a.DetailURI, 80) + "`"
	}
	if r.detailHashSource == "empty" {
		source = "the sha256 of no bytes (no detail URI)"
	}
	md := fmt.Sprintf("# Unsigned Advert Post Built (Not Submitted)\n\n"+
		"**Layout:** legacy, until %s; for the identity layout use vector_build_marketplace_advert_post\n"+
		"**Advert ref (after submit):** `%s`\n"+
		"**Supplier key:** `%s` (the key of changeAddress; only it can retire the advert)\n"+
		"**Capability:** `%s`, model `%s`, up to %d output tokens\n"+
		"**Per job:** a buyer locks price %s + supplier bond %s + buyer bond %s; on Accept the supplier receives price + supplier bond and the buyer bond returns to the buyer\n"+
		"**Processing window:** %d ms\n**Endpoint host:** `%s`\n**Detail URI:** %s, detail hash `%s` (%s)\n"+
		"**Deposit locked:** %s (returns to you when you retire the advert with vector_build_marketplace_advert_retire)\n"+
		"**Valid until:** %s (sign and submit before then, or build it again)\n"+
		"**Estimated fee:** %s\n**Collateral kept aside:** %s%s\n\n%s\n\n"+
		"**Unsigned TX CBOR:**\n```\n%s\n```\n\n%s Once it confirms, vector_marketplace_get_supplier { advert_ref } reads the advert back.",
		EscrowSwitchName, r.ref, a.Supplier, render.Cell(a.Capability, 80), render.Cell(a.Model, 80), a.MaxOutputTokens,
		render.Units(a.Price), render.Units(a.SupplierBond), render.Units(a.BuyerBond), a.MaxProcessingMS, render.Cell(r.endpointHost, 80),
		detail, a.DetailHash, source, render.Units(r.deposit), render.ISO(r.until), render.Units(r.built.Fee), kept, warning, advertRuntimeNote,
		r.built.CBOR, signCopy)
	return render.WithJSON(md, map[string]any{
		"layout": "legacy", "advert_ref": r.ref, "supplier_pkh": a.Supplier, "capability_id": a.Capability,
		"deposit_lovelace": strconv.FormatInt(r.deposit, 10), "advertised_at": a.AdvertisedAt, "valid_to": r.until,
		"detail_hash": a.DetailHash, "detail_hash_source": r.detailHashSource, "tx_hash": r.built.Hash,
		"fee": strconv.FormatInt(r.built.Fee, 10), "collateral_kept": r.collateralKept,
	})
}
