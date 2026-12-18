// Package agents serves read-only Vector agent network tools.
package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const didForms = "did:vector:<64 hex> (canonical) or did:vector:agent:<policyId>:<nftAssetName> (legacy)"

// Register adds the three agent network reads. They do not require an identity deployment.
func Register(tools map[string]server.Handler, c *provider.Client, _ *deployment.Deployment) {
	tools["vector_resolve_did"] = resolveDIDTool
	tools["vector_get_agent_profile"] = getAgentProfile(c)
	tools["vector_discover_agents"] = discoverAgents(c)
}

func resolveDIDTool(ctx context.Context, raw json.RawMessage) (string, error) {
	var args struct {
		DID         string  `json:"did"`
		VersionID   *string `json:"versionId"`
		VersionTime *string `json:"versionTime"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", err
	}
	answer, err := ResolveDID(ctx, args.DID, ResolutionOptions{VersionID: args.VersionID, VersionTime: args.VersionTime})
	if err != nil {
		return render.Failure("resolve DID", err,
			"The identity gateway may be unreachable; retry in a minute", "Check the DID: "+didForms), nil
	}
	message := ResolutionError(answer.Result)
	if message == "" {
		meta := answer.Result.DocumentMetadata
		status, ok := effectiveStatus(meta)
		if !ok {
			status = "not given"
		}
		message = "effective status " + status
		if meta["deactivated"] == true {
			message = "deactivated; " + message
		}
	}
	fence := resolutionFence(answer.Body)
	return fmt.Sprintf("# DID resolution\n\n**DID:** %s\n**HTTP status:** %d (%s)\n\nThe resolution result from the identity gateway, unchanged:\n\n%sjson\n%s\n%s",
		render.Cell(args.DID, 200), answer.Status, render.Cell(message, 200), fence, answer.Body, fence), nil
}

// A run of backticks in the body cannot close this fence.
func resolutionFence(body string) string {
	longest, run := 2, 0
	for i := range len(body) {
		if body[i] == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", longest+1)
}
