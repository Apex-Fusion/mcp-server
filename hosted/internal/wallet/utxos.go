package wallet

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

func ListUTxOs(client *provider.Client) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var p struct {
			Address string `json:"address"`
		}
		if err := json.Unmarshal(raw, &p); err != nil {
			return "", err
		}
		us, err := client.UTxOs(ctx, p.Address)
		if err != nil {
			return "Failed to get UTxOs: " + err.Error(), nil
		}
		if len(us) == 0 {
			return "No UTxOs found for " + p.Address, nil
		}
		var text strings.Builder
		fmt.Fprintf(&text, "# UTxOs for %s\n\nTotal: %d UTxO(s)\n", p.Address, len(us))
		for i, u := range us {
			coin := u.Output.Amount()
			amount := "0"
			if coin.Sign() != 0 {
				amount = render.Units(coin.Int64())
			}
			fmt.Fprintf(&text, "\n%d. %s#%d - %s AP3X", i+1, u.Id.Id(), u.Id.Index(), amount)
			if assets := u.Output.Assets(); assets != nil {
				count := 0
				for _, policy := range assets.Policies() {
					count += len(assets.Assets(policy))
				}
				if count > 0 {
					fmt.Fprintf(&text, " + %d token(s)", count)
				}
			}
		}
		return text.String(), nil
	}
}
