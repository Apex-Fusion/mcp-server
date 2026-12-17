package vault

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/delegation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const (
	koiosPage     = 500
	koiosRowLimit = 5_000
	koiosMaxBytes = 16 << 20
)

var errKoiosList = errors.New("Koios returned a non-list response")

type koiosList []json.RawMessage

func (r *koiosList) UnmarshalJSON(raw []byte) error {
	if len(raw) == 0 || raw[0] != '[' {
		return errKoiosList
	}
	return json.Unmarshal(raw, (*[]json.RawMessage)(r))
}

func koiosRows(ctx context.Context, c *provider.Client, path string, body any) ([]json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var rows koiosList
	if err := c.KoiosLimited(ctx, path, body, &rows, koiosMaxBytes); err != nil {
		if errors.Is(err, errKoiosList) {
			route, _, _ := strings.Cut(path, "?")
			return nil, fmt.Errorf("Koios %s: %w", route, errKoiosList)
		}
		return nil, err
	}
	return rows, nil
}

type koiosRef struct {
	Hash  string  `json:"tx_hash"`
	Index *uint32 `json:"tx_index"`
}

func (r koiosRef) ref() string {
	if r.Index == nil || !isHex(r.Hash, 32) {
		return ""
	}
	return formatRef(strings.ToLower(r.Hash), *r.Index)
}

type koiosAsset struct {
	Policy   string `json:"policy_id"`
	Name     string `json:"asset_name"`
	Quantity string `json:"quantity"`
}

type koiosOutput struct {
	koiosRef
	Address string        `json:"address"`
	Value   string        `json:"value"`
	Assets  *[]koiosAsset `json:"asset_list"`
	Inline  struct {
		Bytes string `json:"bytes"`
	} `json:"inline_datum"`
}

func (row koiosOutput) soleToken(policy string) string {
	var name string
	var total int
	for _, asset := range *row.Assets {
		if !strings.EqualFold(asset.Policy, policy) {
			continue
		}
		if !isHex(asset.Name, 32) || name != "" && !strings.EqualFold(name, asset.Name) {
			return ""
		}
		name = asset.Name
		switch strings.TrimLeft(asset.Quantity, "0") {
		case "":
		case "1":
			total++
		default:
			return ""
		}
	}
	if total != 1 {
		return ""
	}
	return strings.ToLower(name)
}

type tooManyMatches struct{ credential, narrow string }

func (e *tooManyMatches) Error() string {
	return fmt.Sprintf("%d or more outputs match at the script %s. %s", koiosRowLimit, e.credential, e.narrow)
}

func credentialRows(ctx context.Context, c *provider.Client, credential string, query url.Values, narrow string, use func(koiosOutput, string, int64)) error {
	body := map[string]any{"_payment_credentials": []string{credential}, "_extended": true}
	query.Set("order", "tx_hash.asc,tx_index.asc")
	seen := make(map[string]struct{})
	for offset := 0; ; {
		limit := min(koiosPage, koiosRowLimit-offset)
		query.Set("offset", strconv.Itoa(offset))
		query.Set("limit", strconv.Itoa(limit))
		rows, err := koiosRows(ctx, c, "credential_utxos?"+query.Encode(), body)
		if err != nil {
			return err
		}
		offset += len(rows)
		if offset >= koiosRowLimit {
			return &tooManyMatches{credential: credential, narrow: narrow}
		}
		for _, raw := range rows {
			var row koiosOutput
			if json.Unmarshal(raw, &row) != nil {
				continue
			}
			ref := row.ref()
			if ref == "" {
				continue
			}
			if _, dup := seen[ref]; dup {
				continue
			}
			seen[ref] = struct{}{}
			value, err := strconv.ParseUint(row.Value, 10, 63)
			if err != nil || row.Address == "" {
				continue
			}
			if row.Assets == nil {
				return fmt.Errorf("Koios gave the output %s with no asset list: the answer is incomplete, so its tokens are unknown", ref)
			}
			if validAssets(*row.Assets) {
				use(row, ref, int64(value))
			}
		}
		if len(rows) < limit {
			return nil
		}
	}
}

func validAssets(assets []koiosAsset) bool {
	for _, asset := range assets {
		if !isHex(asset.Policy, 28) || !isHex(asset.Name, len(asset.Name)/2) || asset.Quantity == "" {
			return false
		}
		for _, byte := range asset.Quantity {
			if byte < '0' || byte > '9' {
				return false
			}
		}
	}
	return true
}

func listedVaults(ctx context.Context, c *provider.Client, d *deployment.Deployment, needle, narrow string, keep func(datum) bool) ([]output, error) {
	query := url.Values{"inline_datum->>bytes": {"like.*" + needle + "*"}}
	var outputs []output
	err := credentialRows(ctx, c, d.VaultHash, query, narrow, func(row koiosOutput, ref string, coin int64) {
		if row.Inline.Bytes == "" {
			return
		}
		raw, err := hex.DecodeString(row.Inline.Bytes)
		if err != nil {
			return
		}
		v, err := decodeDatum(raw)
		if err != nil || !keep(v) {
			return
		}
		addr, err := common.NewAddress(row.Address)
		if err == nil && common.CheckAddressFullyConsumed(addr) == nil && atVault(addr, d.VaultHash) {
			outputs = append(outputs, output{ref: ref, address: row.Address, lovelace: coin, vault: v})
		}
	})
	return outputs, err
}

func listedDelegators(ctx context.Context, c *provider.Client, d *deployment.Deployment) (map[string]delegation.Delegator, error) {
	filter, err := json.Marshal([]map[string]string{{"policy_id": d.DelegationHash}})
	if err != nil {
		return nil, err
	}
	query := url.Values{"asset_list": {"cs." + string(filter)}}
	owners := make(map[string]delegation.Delegator)
	err = credentialRows(ctx, c, d.DelegationHash, query, "Give the delegation to narrow the read.", func(row koiosOutput, _ string, _ int64) {
		if row.Address != d.DelegationAddress || row.Inline.Bytes == "" {
			return
		}
		id := row.soleToken(d.DelegationHash)
		if id == "" {
			return
		}
		raw, err := hex.DecodeString(row.Inline.Bytes)
		if err != nil {
			return
		}
		datum, err := delegation.Decode(raw)
		if err == nil {
			owners[id] = datum.Delegator
		}
	})
	if err != nil {
		return nil, err
	}
	return owners, nil
}
