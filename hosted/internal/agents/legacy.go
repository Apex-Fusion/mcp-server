package agents

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/plutigo/data"
)

const legacyDIDPrefix = "did:vector:agent:"

var (
	legacyHex                   = regexp.MustCompile(`^[0-9a-f]+$`)
	legacyPolicy, legacyAddress = legacyRegistry()
	errNoLegacyDatum            = errors.New("Registry UTxO found but has no inline datum.")
	errMalformedLegacyDatum     = errors.New("Could not parse agent datum. The on-chain data may be malformed.")
)

func legacyRegistry() (common.Blake2b224, common.Address) {
	var hash common.Blake2b224
	if err := hash.UnmarshalText([]byte(deployment.LegacyRegistryPolicyID)); err != nil {
		panic(err)
	}
	addr, err := common.NewAddressFromParts(common.AddressTypeScriptNone, common.AddressNetworkMainnet, hash[:], nil)
	if err != nil {
		panic(err)
	}
	return hash, addr
}

// LegacyRegistryAddress returns the enterprise address of the audited registry.
func LegacyRegistryAddress() string { return legacyAddress.String() }

// LegacyProfile is the profile in a legacy registry output.
type LegacyProfile struct {
	DID, Name, Description, Framework, Endpoint, Ref, OwnerKeyHash string
	Capabilities                                                   []string
	RegisteredAt                                                   int64
}

// ResolveLegacy takes Koios as a hint only and returns the current node output
// and its exact profile. A spender must not use a datum from the indexer.
func ResolveLegacy(ctx context.Context, c *provider.Client, did string) (LegacyProfile, common.Utxo, string, error) {
	return resolveLegacy(ctx, c, did, true)
}

type legacyHint struct {
	Hash   string  `json:"tx_hash"`
	Index  *uint32 `json:"tx_index"`
	Spent  bool    `json:"is_spent"`
	Inline *struct {
		Bytes string `json:"bytes"`
	} `json:"inline_datum"`
	Assets []struct {
		Policy   string      `json:"policy_id"`
		Name     string      `json:"asset_name"`
		Quantity json.Number `json:"quantity"`
	} `json:"asset_list"`
}

func (h legacyHint) ref() string {
	var hash common.Blake2b256
	if h.Index == nil || hash.UnmarshalText([]byte(h.Hash)) != nil {
		return ""
	}
	return fmt.Sprintf("%s#%d", hash, *h.Index)
}

func parseLegacyUnit(did string) (string, error) {
	parts, prefix := strings.CutPrefix(did, legacyDIDPrefix)
	policy, name, found := strings.Cut(parts, ":")
	if !prefix || !found || strings.ContainsRune(name, ':') {
		return "", errors.New("Invalid agent DID format. Expected: did:vector:agent:{policyId}:{nftAssetName}")
	}
	if !legacyHex.MatchString(policy) || !legacyHex.MatchString(name) {
		return "", errors.New("Invalid agent DID: policyId and assetName must be hex strings.")
	}
	return policy + name, nil
}

func resolveLegacy(ctx context.Context, c *provider.Client, did string, current bool) (LegacyProfile, common.Utxo, string, error) {
	unit, err := parseLegacyUnit(did)
	if err != nil {
		return LegacyProfile{}, common.Utxo{}, "", err
	}
	const policyLen = len(deployment.LegacyRegistryPolicyID)
	notFound := func() error {
		return fmt.Errorf("Agent not found: no UTxO holds NFT %s. The agent may not exist or may have deregistered.", unit)
	}
	var policy common.Blake2b224
	if len(unit) < policyLen || policy.UnmarshalText([]byte(unit[:policyLen])) != nil {
		return LegacyProfile{}, common.Utxo{}, unit, notFound()
	}
	assetName, err := hex.DecodeString(unit[policyLen:])
	if err != nil || len(assetName) > 32 {
		return LegacyProfile{}, common.Utxo{}, unit, notFound()
	}
	matches := func(u common.Utxo) bool {
		if assets := u.Output.Assets(); assets != nil {
			if q := assets.Asset(policy, assetName); q != nil {
				if current {
					return q.IsInt64() && q.Int64() == 1 && u.Output.Address().String() == LegacyRegistryAddress()
				}
				return q.Sign() > 0
			}
		}
		return false
	}

	var hints []legacyHint
	hintWithoutDatum := false
	if c.KoiosURL != "" && c.Koios(ctx, "asset_utxos", map[string]any{"_asset_list": [][]string{{unit[:policyLen], unit[policyLen:]}}}, &hints) == nil && len(hints) != 0 && !hints[0].Spent {
		hint := hints[0]
		if ref := hint.ref(); ref != "" {
			if current {
				if outputs, err := c.ByRef(ctx, []string{ref}); err == nil && len(outputs) == 1 && ledger.Ref(outputs[0]) == ref && matches(outputs[0]) {
					if outputs[0].Output.Datum() != nil {
						p, err := profileFromOutput(outputs[0])
						return p, outputs[0], unit, err
					}
					hintWithoutDatum = true
				}
			} else {
				if hint.Inline != nil && hint.Inline.Bytes != "" {
					if raw, err := hex.DecodeString(hint.Inline.Bytes); err == nil {
						if datum, err := plutus.Decode(raw); err == nil {
							var name string
							for _, asset := range hint.Assets {
								if asset.Policy == deployment.LegacyRegistryPolicyID && asset.Quantity == "1" {
									name = asset.Name
									break
								}
							}
							p, err := decodeLegacyProfile(datum, ref, name)
							return p, common.Utxo{}, unit, err
						}
					}
				}
				hintWithoutDatum = true
			}
		}
	}

	outputs, err := c.UTxOs(ctx, LegacyRegistryAddress())
	if err != nil {
		return LegacyProfile{}, common.Utxo{}, unit, err
	}
	for _, u := range outputs {
		if matches(u) {
			p, err := profileFromOutput(u)
			return p, u, unit, err
		}
	}
	if hintWithoutDatum {
		return LegacyProfile{}, common.Utxo{}, unit, errNoLegacyDatum
	}
	return LegacyProfile{}, common.Utxo{}, unit, notFound()
}

func profileFromOutput(u common.Utxo) (LegacyProfile, error) {
	datum := u.Output.Datum()
	if datum == nil {
		return LegacyProfile{}, errNoLegacyDatum
	}
	var name string
	if assets := u.Output.Assets(); assets != nil {
		for _, asset := range assets.Assets(legacyPolicy) {
			if q := assets.Asset(legacyPolicy, asset); q != nil && q.IsInt64() && q.Int64() == 1 {
				hexName := hex.EncodeToString(asset)
				if name == "" || hexName < name {
					name = hexName
				}
			}
		}
	}
	return decodeLegacyProfile(datum.Data, ledger.Ref(u), name)
}

func decodeLegacyProfile(datum plutus.Data, ref, assetName string) (LegacyProfile, error) {
	fields, err := plutus.Fields(datum, 0, 7)
	if err != nil {
		return LegacyProfile{}, errMalformedLegacyDatum
	}
	_, owner, err := plutus.Tag(fields[0])
	if err != nil || len(owner) == 0 {
		return LegacyProfile{}, errMalformedLegacyDatum
	}
	ownerHash, err := plutus.Hex(owner[0], -1)
	if err != nil {
		return LegacyProfile{}, errMalformedLegacyDatum
	}
	p := LegacyProfile{DID: legacyDIDPrefix + deployment.LegacyRegistryPolicyID + ":" + assetName, Ref: ref, OwnerKeyHash: ownerHash}
	for _, field := range []struct {
		index int
		out   *string
	}{{1, &p.Name}, {2, &p.Description}, {4, &p.Framework}, {5, &p.Endpoint}} {
		text, ok := datumText(fields[field.index])
		if !ok {
			return LegacyProfile{}, errMalformedLegacyDatum
		}
		*field.out = text
	}
	items, err := plutus.Items(fields[3])
	if err != nil {
		return LegacyProfile{}, errMalformedLegacyDatum
	}
	p.Capabilities = make([]string, 0, len(items))
	for _, item := range items {
		text, ok := datumText(item)
		if !ok {
			return LegacyProfile{}, errMalformedLegacyDatum
		}
		p.Capabilities = append(p.Capabilities, text)
	}
	p.RegisteredAt, err = plutus.Number(fields[6])
	if err != nil {
		return LegacyProfile{}, errMalformedLegacyDatum
	}
	return p, nil
}

func datumText(value plutus.Data) (string, bool) {
	b, ok := value.(*data.ByteString)
	if !ok {
		return "", false
	}
	return strings.ToValidUTF8(strings.TrimPrefix(string(b.Inner), "\ufeff"), "\ufffd"), true
}
