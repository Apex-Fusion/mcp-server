package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/governance"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identity"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/jury"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

type networkProof struct {
	Status      string   `json:"status"`
	OgmiosMagic uint32   `json:"ogmios_magic"`
	KoiosMagic  uint32   `json:"koios_magic"`
	Families    []string `json:"families"`
}

// The release checks these values against its independent network profile.
// Health and tools/list alone also succeed on an unconfigured server.
func readiness(c *provider.Client, d *deployment.Deployment) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		proof := networkProof{Families: []string{}}
		w.Header().Set("Cache-Control", "no-store")
		if err := proof.check(ctx, c, d); err != nil {
			// The error can contain manifest or endpoint details.
			http.Error(w, "deployment is not ready", http.StatusServiceUnavailable)
			return
		}
		proof.Status = "ok"
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(proof)
	})
}

func (p *networkProof) check(ctx context.Context, c *provider.Client, d *deployment.Deployment) error {
	var genesis struct {
		Magic uint32 `json:"networkMagic"`
	}
	if err := c.RPC(ctx, "queryNetwork/genesisConfiguration", map[string]string{"era": "shelley"}, &genesis); err != nil {
		return err
	}
	var rows []struct {
		Magic json.Number `json:"networkmagic"`
	}
	if err := c.KoiosGet(ctx, "genesis", &rows); err != nil {
		return err
	}
	if len(rows) != 1 || genesis.Magic == 0 {
		return errors.New("missing network identity")
	}
	magic, err := rows[0].Magic.Int64()
	if err != nil || magic != int64(genesis.Magic) {
		return errors.New("the node and indexer must use the same network")
	}
	p.OgmiosMagic, p.KoiosMagic = genesis.Magic, uint32(magic)
	if _, err := c.Tip(ctx); err != nil {
		return err
	}
	// The candidate must be able to price a transaction before it takes traffic.
	if _, err := c.Parameters(ctx); err != nil {
		return err
	}
	if d != nil {
		_, module1, err := identity.Config(ctx, c, d)
		if err != nil {
			return err
		}
		refs := []string{d.IdentityRef, d.AttestationRef, d.DelegationRef, d.EscrowRef, d.VaultRef, d.AdvertRef, d.Module1Ref}
		hashes := []string{d.IdentityHash, d.AttestationHash, d.DelegationHash, d.EscrowHash, d.VaultHash, d.AdvertHash, module1}
		outputs, err := c.ByRef(ctx, refs)
		if err != nil {
			return err
		}
		for i, ref := range refs {
			found := false
			for _, u := range outputs {
				if script := u.Output.ScriptRef(); ledger.Ref(u) == ref && script != nil && script.Hash().String() == hashes[i] {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("missing or incorrect identity reference %s", ref)
			}
		}
		p.Families = append(p.Families, "identity")
	}
	govern, err := governance.Ready(ctx, c, d)
	if err != nil {
		return err
	}
	if govern {
		p.Families = append(p.Families, "governance")
	}
	module, jurors, err := jury.Ready(ctx, c, d)
	if err != nil {
		return err
	}
	if module {
		p.Families = append(p.Families, "module1")
	}
	if jurors {
		p.Families = append(p.Families, "jury")
	}
	return ctx.Err()
}
