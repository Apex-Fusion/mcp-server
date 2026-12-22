// Package tools joins the tool families into the published tool set.
package tools

import (
	"fmt"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/agents"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/attestation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/cosign"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/delegation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/governance"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/history"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/identitybuild"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/jury"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/marketplace"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/reputation"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/vault"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/wallet"
)

const count = 87

// Load registers every tool. A nil deployment leaves the identity tools listed;
// they answer that the server has no identity deployment.
func Load(client *provider.Client, d *deployment.Deployment) (map[string]server.Handler, error) {
	tools := map[string]server.Handler{
		"vector_get_utxos": wallet.ListUTxOs(client),
	}
	wallet.RegisterBuilds(tools, client, d)
	wallet.RegisterOps(tools, client, d)
	agents.Register(tools, client, d)
	history.Register(tools, client, d)
	identitybuild.Register(tools, client, d)
	attestation.Register(tools, client, d)
	delegation.Register(tools, client, d)
	cosign.Register(tools, client, d)
	vault.Register(tools, client, d)
	marketplace.RegisterReads(tools, client, d)
	marketplace.RegisterAdverts(tools, client, d)
	marketplace.RegisterPost(tools, client, d)
	marketplace.RegisterSpends(tools, client, d)
	marketplace.RegisterJobs(tools, client, d)
	reputation.Register(tools, client, d)
	if err := governance.Register(tools, client, d); err != nil {
		return nil, err
	}
	if err := jury.Register(tools, client, d); err != nil {
		return nil, err
	}
	jury.RegisterModule(tools, client, d)
	if len(tools) != count {
		return nil, fmt.Errorf("incomplete tool set: registered %d of %d", len(tools), count)
	}
	return tools, nil
}
