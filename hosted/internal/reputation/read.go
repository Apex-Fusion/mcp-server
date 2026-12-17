package reputation

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const maxAgentsPerRead = 50

type stakeRead struct {
	Ref          string   `json:"ref"`
	Amount       int64    `json:"stake_amount,string"`
	Lovelace     int64    `json:"lovelace,string"`
	Capabilities []string `json:"capabilities"`
	Updated      int64    `json:"last_updated"`
	Locks        int      `json:"challenge_locks"`
	StakeID      string   `json:"stake_id"`
	Owner        string   `json:"owner_key_hash"`
	History      string   `json:"history_points"`
}

type agentStakes struct {
	DID    string      `json:"did"`
	Token  string      `json:"token_unit"`
	Total  int64       `json:"total,string"`
	Stakes []stakeRead `json:"stakes"`
}

type koiosRow struct {
	Hash    json.RawMessage `json:"tx_hash"`
	Index   json.RawMessage `json:"tx_index"`
	Address json.RawMessage `json:"address"`
	Value   json.RawMessage `json:"value"`
	Spent   json.RawMessage `json:"is_spent"`
	Datum   json.RawMessage `json:"inline_datum"`
	Assets  json.RawMessage `json:"asset_list"`
}

func readStakes(ctx context.Context, c *provider.Client, dids []string) ([]agentStakes, error) {
	if len(dids) == 0 {
		return nil, errors.New("Name at least one agent.")
	}
	if len(dids) > maxAgentsPerRead {
		return nil, fmt.Errorf("Name at most %d agents in one read.", maxAgentsPerRead)
	}
	request := struct {
		Assets   [][2]string `json:"_asset_list"`
		Extended bool        `json:"_extended"`
	}{Assets: make([][2]string, 0, len(dids)), Extended: true}
	agents := make([]agentStakes, 0, len(dids))
	ids := make([]string, 0, len(dids))
	seenIDs := make(map[string]bool, len(dids))
	byName := make(map[string]int, len(dids))
	for _, did := range dids {
		id, err := agentID(did)
		if err != nil {
			return nil, err
		}
		if seenIDs[id] {
			continue
		}
		seenIDs[id] = true
		name := hex.EncodeToString(tokenName(id))
		byName[name] = len(agents)
		ids = append(ids, id)
		request.Assets = append(request.Assets, [2]string{reputationPolicy, name})
		agents = append(agents, agentStakes{DID: "did:vector:" + id, Token: reputationPolicy + name, Stakes: make([]stakeRead, 0)})
	}

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var rows []json.RawMessage
	if err := c.Koios(ctx, "asset_utxos", request, &rows); err != nil {
		_, detail, _ := strings.Cut(err.Error(), ": ")
		var wrongType *json.UnmarshalTypeError
		if detail == "null response" || errors.As(err, &wrongType) {
			return nil, errors.New("Koios asset_utxos: Koios returned a non-list response")
		}
		if detail == "invalid response" {
			return nil, errors.New("Koios asset_utxos: the answer is not JSON")
		}
		status, _, _ := strings.Cut(detail, " ")
		if n, err := strconv.Atoi(status); err == nil && n >= 100 && n <= 599 {
			return nil, fmt.Errorf("Koios asset_utxos answered %d", n)
		}
		return nil, err
	}
	seenRefs := make(map[string]bool, len(rows))
	for _, raw := range rows {
		var row koiosRow
		if string(raw) == "null" || json.Unmarshal(raw, &row) != nil {
			return nil, fmt.Errorf("Koios asset_utxos returned a row that is not an object: %.80s.", raw)
		}
		if string(row.Spent) == "true" {
			continue
		}
		hash, ok := readJSONString(row.Hash)
		hash = strings.ToLower(hash)
		index, indexErr := strconv.ParseFloat(string(row.Index), 64)
		if !ok || !lowerHex(hash, 32) || indexErr != nil || index != math.Trunc(index) || index < 0 || index > math.MaxUint32 {
			return nil, fmt.Errorf("Koios asset_utxos returned a row with no readable output reference (tx_hash %s, tx_index %s).", rawJSON(row.Hash), rawJSON(row.Index))
		}
		ref := hash + "#" + strconv.FormatUint(uint64(index), 10)
		address, ok := readJSONString(row.Address)
		if !ok {
			return nil, fmt.Errorf("The Koios row of the output %s has no address.", ref)
		}
		if address != reputationAddress || seenRefs[ref] {
			continue
		}
		agentIndex, s, err := readStakeRow(row, ref, ids, byName)
		if err != nil {
			return nil, err
		}
		a := &agents[agentIndex]
		if (s.Amount > 0 && a.Total > math.MaxInt64-s.Amount) || (s.Amount < 0 && a.Total < math.MinInt64-s.Amount) {
			return nil, fmt.Errorf("The total of the stakes of %s is out of range.", a.DID)
		}
		seenRefs[ref] = true
		a.Total += s.Amount
		a.Stakes = append(a.Stakes, s)
	}
	for i := range agents {
		slices.SortFunc(agents[i].Stakes, func(a, b stakeRead) int { return strings.Compare(a.Ref, b.Ref) })
	}
	return agents, nil
}

func readStakeRow(row koiosRow, ref string, ids []string, byName map[string]int) (int, stakeRead, error) {
	var assets []json.RawMessage
	if json.Unmarshal(row.Assets, &assets) != nil || len(assets) == 0 {
		return 0, stakeRead{}, fmt.Errorf("The stake address output %s has no asset list in the Koios answer.", ref)
	}
	index := -1
	for _, raw := range assets {
		var asset struct {
			Policy   string          `json:"policy_id"`
			Name     string          `json:"asset_name"`
			Quantity json.RawMessage `json:"quantity"`
		}
		if json.Unmarshal(raw, &asset) != nil || asset.Policy != reputationPolicy {
			continue
		}
		if i, ok := byName[asset.Name]; ok {
			quantity, ok := readJSONString(asset.Quantity)
			if !ok {
				quantity = rawJSON(asset.Quantity)
				if q, err := strconv.ParseFloat(quantity, 64); err == nil && q == 1 {
					quantity = "1"
				}
			}
			if quantity != "1" {
				return 0, stakeRead{}, fmt.Errorf("The stake address output %s holds %s of the stake token of %s, not 1.", ref, quantity, ids[i])
			}
			index = i
			break
		}
	}
	if index < 0 {
		return 0, stakeRead{}, fmt.Errorf("The stake address output %s holds none of the stake tokens that were asked for.", ref)
	}
	var datum struct {
		Bytes *string `json:"bytes"`
	}
	if json.Unmarshal(row.Datum, &datum) != nil || datum.Bytes == nil {
		return 0, stakeRead{}, fmt.Errorf("The stake output %s has no inline datum.", ref)
	}
	raw, err := hex.DecodeString(*datum.Bytes)
	if err != nil {
		return 0, stakeRead{}, fmt.Errorf("The stake output %s does not decode: not a stake datum (not Plutus data).", ref)
	}
	d, err := decodeStakeDatum(raw)
	if err != nil {
		return 0, stakeRead{}, fmt.Errorf("The stake output %s does not decode: %s.", ref, err)
	}
	if id := ids[index]; d.agent != id {
		return 0, stakeRead{}, fmt.Errorf("The stake output %s holds the stake token of %s but its datum names %s.", ref, id, d.agent)
	}
	value, valid := readJSONString(row.Value)
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			valid = false
			break
		}
	}
	lovelace, err := strconv.ParseInt(value, 10, 64)
	if !valid || err != nil {
		return 0, stakeRead{}, fmt.Errorf("The stake output %s has no AP3X amount that can be read.", ref)
	}
	return index, stakeRead{
		Ref: ref, Amount: d.amount, Lovelace: lovelace, Capabilities: capabilitiesText(d.capabilities), Updated: d.updated,
		Locks: len(d.locks), StakeID: d.stakeID, Owner: d.owner, History: d.history.Inner.String(),
	}, nil
}

func rawJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "undefined"
	}
	return string(raw)
}

func readJSONString(raw json.RawMessage) (string, bool) {
	var s string
	ok := len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &s) == nil
	return s, ok
}

func stakesText(agents []agentStakes) (string, error) {
	var md strings.Builder
	fmt.Fprintf(&md, "# Reputation Stakes\n\n**Reputation policy:** `%s` (stake address `%s`)\n\n| agent | stakes | sum of stake_amount (AP3X) |\n|---|---|---|", reputationPolicy, reputationAddress)
	for _, a := range agents {
		fmt.Fprintf(&md, "\n| `%s` | %d | %s |", a.DID, len(a.Stakes), render.Units(a.Total))
	}
	for _, a := range agents {
		if len(a.Stakes) == 0 {
			continue
		}
		fmt.Fprintf(&md, "\n\n**%s**, sum %s:", a.DID, ada(a.Total))
		for _, s := range a.Stakes {
			fmt.Fprintf(&md, "\n- `%s`: %s counted (%s in the output); capabilities %s; last_updated %s; %d challenge lock(s); stake_id `%s`; owner `%s`", s.Ref, ada(s.Amount), ada(s.Lovelace), capabilitiesLine(s.Capabilities), isoOrRaw(s.Updated), s.Locks, s.StakeID, s.Owner)
		}
	}
	return render.WithJSON(md.String(), struct {
		Policy  string        `json:"reputation_policy"`
		Address string        `json:"stake_address"`
		Agents  []agentStakes `json:"agents"`
	}{reputationPolicy, reputationAddress, agents})
}
