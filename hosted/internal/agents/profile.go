package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
)

func getAgentProfile(c *provider.Client) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var args struct {
			DID string `json:"agent_id"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		did := args.DID
		switch {
		case CanonicalDID.MatchString(did):
			answer, err := ResolveDID(ctx, did, ResolutionOptions{})
			if err == nil {
				message, hasError := resolutionError(answer.Result)
				if answer.Status == http.StatusNotFound {
					if !hasError {
						message = "NOT_FOUND"
					}
					return "Agent not found: " + render.Cell(message, 200) + ". The DID names no record in the identity registry or the legacy registry.", nil
				}
				if message == "" {
					return canonicalProfile(did, answer.Result)
				}
				err = fmt.Errorf("the identity gateway answered HTTP %d (%s)", answer.Status, message)
			}
			return render.Failure("get agent profile", err,
				"The identity gateway may be unreachable; retry in a minute",
				"vector_resolve_did { did } shows the full resolution result"), nil
		case strings.HasPrefix(did, legacyDIDPrefix):
			profile, _, _, err := resolveLegacy(ctx, c, did, false)
			if err == nil {
				var text string
				text, err = legacyProfileText(profile)
				if err == nil {
					return text, nil
				}
			}
			return fmt.Sprintf(`Failed to get agent profile: %s

**Troubleshooting Tips:**
1. Verify the DID format: %s
2. The agent may not be registered or may have deregistered
3. Verify the configured Koios endpoint is reachable`, err, didForms), nil
		default:
			return fmt.Sprintf("Failed to get agent profile: %s is not a did:vector DID. Expected %s.", render.Cell(did, 120), didForms), nil
		}
	}
}

func effectiveStatus(meta map[string]any) (string, bool) {
	status, _ := meta["vectorStatus"].(map[string]any)
	effective, ok := status["effective"].(string)
	if reason, hasReason := status["effectiveReason"].(string); ok && hasReason {
		return effective + " (" + reason + ")", true
	}
	return effective, ok
}

type profileKey struct {
	ID                 string   `json:"id"`
	Type               *string  `json:"type"`
	Purposes           []string `json:"purposes"`
	Controller         bool     `json:"controller"`
	PublicKeyMultibase *string  `json:"publicKeyMultibase"`
}

func stringsIn(value any) []string {
	items, _ := value.([]any)
	values := make([]string, 0, len(items))
	for _, v := range items {
		if text, ok := v.(string); ok {
			values = append(values, text)
		}
	}
	return values
}

func fragment(value any) string {
	s, _ := value.(string)
	if i := strings.IndexByte(s, '#'); i >= 0 {
		return s[i:]
	}
	return ""
}

func keysOf(result ResolutionResult) []profileKey {
	listed, _ := result.DocumentMetadata["vectorKeys"].([]any)
	methods, _ := result.Document["verificationMethod"].([]any)
	invocation, _ := result.Document["capabilityInvocation"].([]any)
	controller := ""
	if len(invocation) != 0 {
		controller = fragment(invocation[0])
	}
	keyOf := func(id string, public any) profileKey {
		key := profileKey{ID: id, Purposes: []string{}, Controller: controller != "" && id == controller}
		if s, ok := public.(string); ok {
			key.PublicKeyMultibase = &s
		}
		for _, value := range listed {
			meta, _ := value.(map[string]any)
			if meta["id"] != id {
				continue
			}
			if s, ok := meta["type"].(string); ok {
				key.Type = &s
			}
			key.Purposes = stringsIn(meta["purposes"])
			break
		}
		return key
	}
	keys := make([]profileKey, 0, max(len(methods), len(listed)))
	seen := make(map[string]bool)
	for _, value := range methods {
		vm, _ := value.(map[string]any)
		if id := fragment(vm["id"]); id != "" {
			keys = append(keys, keyOf(id, vm["publicKeyMultibase"]))
			seen[id] = true
		}
	}
	for _, value := range listed {
		meta, _ := value.(map[string]any)
		if id, ok := meta["id"].(string); ok && !seen[id] {
			keys = append(keys, keyOf(id, nil))
			seen[id] = true
		}
	}
	return keys
}

func canonicalProfile(did string, result ResolutionResult) (string, error) {
	meta := result.DocumentMetadata
	profile, _ := meta["vectorProfile"].(map[string]any)
	ledger, _ := meta["vectorLedger"].(map[string]any)
	deactivated := meta["deactivated"] == true
	capabilities := stringsIn(profile["capabilities"])
	keyList := keysOf(result)
	status, hasStatus := effectiveStatus(meta)
	if !hasStatus {
		status = "(not given)"
	}
	status = render.Cell(status, 80)
	if deactivated {
		status += " - the DID is deactivated"
	}

	var md strings.Builder
	fmt.Fprintf(&md, "# Agent Profile\n\n**DID:** %s\n**Origin:** %s\n**Effective status:** %s\n**Name:** %s\n**Description:** %s\n\n**Capabilities:**\n",
		did, orDefault(textCell(meta["vectorOrigin"], 80), "(not given)"), status,
		orDefault(textCell(profile["name"], 120), "(not given)"), orDefault(textCell(profile["description"], 400), "(not given)"))
	if len(capabilities) == 0 {
		md.WriteString("- (none listed)\n")
	}
	for _, capability := range capabilities {
		fmt.Fprintf(&md, "- %s\n", render.Cell(capability, 80))
	}
	fmt.Fprintf(&md, "\n**Framework:** %s\n**Endpoint:** %s\n",
		orDefault(textCell(profile["framework"], 80), "(not specified)"), orDefault(textCell(profile["endpoint"], 200), "(not specified)"))
	registered := "(not given)"
	if created := textCell(meta["created"], 80); created != "" {
		registered = created + " (block time of the transaction that first minted the identifier)"
	}
	recordCreated := "(not given)"
	if created := textCell(profile["createdAt"], 80); created != "" {
		recordCreated = created + " (the time that the record stores: the end of the validity window of the transaction that created it, or the block time of the mint for a legacy record)"
	}
	fmt.Fprintf(&md, "**Registered:** %s\n**Record created_at:** %s\n\n**Keys:**\n", registered, recordCreated)
	if len(keyList) == 0 {
		md.WriteString("- (none)\n")
	}
	for _, key := range keyList {
		kind := "key"
		if key.Type != nil {
			kind = *key.Type
		}
		if key.Controller {
			if kind != "" {
				kind += ", "
			}
			kind += "controller key"
		}
		fmt.Fprintf(&md, "- `%s` %s", render.Cell(key.ID, 80), kind)
		if len(key.Purposes) != 0 {
			md.WriteString(": " + strings.Join(key.Purposes, ", "))
		}
		if pub := key.PublicKeyMultibase; pub != nil && *pub != "" {
			fmt.Fprintf(&md, " (%s)", render.Cell(*pub, 80))
		}
		md.WriteByte('\n')
	}
	output := "(not given)"
	if ledger != nil {
		output = render.Cell(jsonValueText(ledger["txId"]), 80)
		if index, ok := ledger["outputIndex"].(float64); ok {
			output += "#" + numberText(index)
		}
		output += " (" + render.Cell(jsonValueText(ledger["confirmations"]), 80) + " confirmations)"
	}
	fmt.Fprintf(&md, "\n**Record output:** %s\n\nThe full resolution result: vector_resolve_did { did }.", output)
	return render.WithJSON(md.String(), map[string]any{
		"did":           did,
		"canonical_id":  meta["canonicalId"],
		"created":       meta["created"],
		"origin":        meta["vectorOrigin"],
		"version_id":    meta["versionId"],
		"deactivated":   deactivated,
		"status":        meta["vectorStatus"],
		"profile":       meta["vectorProfile"],
		"keys":          keyList,
		"record_output": ledger,
	})
}

func textCell(value any, maxLen int) string {
	s, _ := value.(string)
	return render.Cell(s, maxLen)
}

func orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func numberText(n float64) string {
	return strconv.FormatFloat(n, 'f', -1, 64)
}

func jsonValueText(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case float64:
		return numberText(v)
	case map[string]any:
		return "[object Object]"
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = jsonValueText(item)
		}
		return strings.Join(parts, ",")
	default:
		return fmt.Sprint(v)
	}
}

func legacyProfileText(p LegacyProfile) (string, error) {
	const dateLimit = 8_640_000_000_000_000
	if p.RegisteredAt < -dateLimit || p.RegisteredAt > dateLimit {
		return "", errors.New("Invalid time value")
	}
	registered := render.ISO(p.RegisteredAt)
	if date := time.UnixMilli(p.RegisteredAt).UTC(); date.Year() < 0 || date.Year() > 9999 {
		registered = fmt.Sprintf("%+07d%s", date.Year(), date.Format("-01-02T15:04:05.000Z"))
	}
	caps := "- (none listed)"
	if len(p.Capabilities) != 0 {
		caps = "- " + strings.Join(p.Capabilities, "\n- ")
	}
	return fmt.Sprintf(`# Agent Profile

**DID:** %s
**Name:** %s
**Description:** %s

**Capabilities:**
%s

**Framework:** %s
**Endpoint:** %s
**Registered:** %s
**Registry UTxO:** %s`, p.DID, p.Name, p.Description, caps, orDefault(p.Framework, "(not specified)"),
		orDefault(p.Endpoint, "(not specified)"), registered, p.Ref), nil
}
