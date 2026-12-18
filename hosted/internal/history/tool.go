// Package history checks an Ed25519 signature against its historical DID document.
package history

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/agents"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

const toolName = "vector_verify_signature_at"

type resolveDID func(context.Context, string, agents.ResolutionOptions) (agents.GatewayAnswer, error)

// Register adds the historical signature verifier. It needs no deployment.
func Register(tools map[string]server.Handler, c *provider.Client, _ *deployment.Deployment) {
	tools[toolName] = handler(c, agents.ResolveDID, time.Now)
}

func handler(c *provider.Client, resolve resolveDID, now func() time.Time) server.Handler {
	node := &nodeReader{client: c}
	return func(ctx context.Context, args json.RawMessage) (string, error) {
		req, refusal := parseRequest(args)
		if refusal != "" {
			return refusedText(refusal)
		}
		r, err := verify(ctx, req, resolve, node, now().UnixMilli())
		if err != nil {
			return render.Failure("check the signature", err,
				"The identity gateway may be unreachable; retry in a minute",
				"vector_resolve_did { did, versionTime } shows the resolution result that this check reads"), nil
		}
		return answerText(r)
	}
}

func verify(ctx context.Context, req request, resolve resolveDID, node *nodeReader, nowMS int64) (*result, error) {
	if req.atMS > nowMS-minAgeMS {
		r, _ := judge(req, nil, nowMS, nodeTip{why: "not read"})
		return r, nil
	}
	// Read the independent tip and history together. Cancel the tip read if
	// there is no historical answer to judge.
	tipCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	tip := make(chan nodeTip, 1)
	go func() { tip <- node.read(tipCtx) }()
	answer, err := resolve(ctx, req.did, agents.ResolutionOptions{VersionTime: &req.at})
	if err != nil {
		return nil, err
	}
	r, wantsDetails := judge(req, &answer, nowMS, <-tip)
	if wantsDetails {
		r.Now.DetailsRead = "not_available"
		current, err := resolve(ctx, req.did, agents.ResolutionOptions{})
		if err == nil {
			fields, _ := current.Result.DocumentMetadata["vectorStatus"].(map[string]any)
			if details := statusOf(fields); details != nil {
				r.Now.Details, r.Now.DetailsRead = details, "second_read"
			}
		}
	}
	return r, nil
}
