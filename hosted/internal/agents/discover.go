package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/marketplace"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/server"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

type discoveredAdvert struct {
	Ref        string `json:"advert_ref"`
	Capability string `json:"capability_id"`
	Model      string `json:"model"`
	Status     string `json:"status"`
	Endpoint   string `json:"endpoint_url"`
}

type discoveredAgent struct {
	DID          *string            `json:"did"`
	AgentID      *string            `json:"agent_id"`
	Suppliers    []string           `json:"supplier_pkhs"`
	Capabilities []string           `json:"capabilities"`
	Adverts      []discoveredAdvert `json:"adverts"`
}

func discoverAgents(c *provider.Client) server.Handler {
	return func(ctx context.Context, raw json.RawMessage) (string, error) {
		var args struct {
			Capability string `json:"capability"`
			Limit      *int   `json:"limit"`
		}
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", err
		}
		rows, err := marketplace.FetchSuppliers(ctx, c)
		if err != nil {
			return render.Failure("discover agents", err,
				"The marketplace indexer may be unreachable; retry in a minute", "Try without capability to see every listed agent"), nil
		}
		limit := 20
		if args.Limit != nil {
			limit = *args.Limit
		}
		found := groupAgents(rows, args.Capability, limit)
		filter := ""
		if args.Capability != "" {
			filter = ` with a capability matching "` + render.Cell(args.Capability, 80) + `"`
		}
		if len(found) == 0 {
			return render.WithJSON("No listed agents found"+filter+".", found)
		}
		return render.WithJSON(discoveryText(found, filter), found)
	}
}

func groupAgents(rows []marketplace.SupplierRow, wanted string, limit int) []discoveredAgent {
	found := []discoveredAgent{}
	groups := make(map[string]int)
	var lower cases.Caser
	if wanted != "" {
		lower = cases.Lower(language.Und)
		wanted = lower.String(wanted)
	}
	for _, row := range rows {
		if wanted != "" && !strings.Contains(lower.String(row.Capability), wanted) {
			continue
		}
		key := row.AgentID
		if key == "" {
			key = "key:" + row.Supplier
		}
		index, ok := groups[key]
		if !ok {
			if len(found) >= limit {
				continue
			}
			agent := discoveredAgent{}
			if row.AgentID != "" {
				id, did := row.AgentID, "did:vector:"+row.AgentID
				agent.AgentID, agent.DID = &id, &did
			}
			index = len(found)
			groups[key] = index
			found = append(found, agent)
		}
		agent := &found[index]
		if !slices.Contains(agent.Suppliers, row.Supplier) {
			agent.Suppliers = append(agent.Suppliers, row.Supplier)
		}
		if !slices.Contains(agent.Capabilities, row.Capability) {
			agent.Capabilities = append(agent.Capabilities, row.Capability)
		}
		agent.Adverts = append(agent.Adverts, discoveredAdvert{
			Ref: row.Ref, Capability: row.Capability, Model: row.Model, Status: row.Status, Endpoint: row.Endpoint,
		})
	}
	return found
}

func discoveryText(found []discoveredAgent, filter string) string {
	var md strings.Builder
	plural := "s"
	if len(found) == 1 {
		plural = ""
	}
	fmt.Fprintf(&md, "# Agent Discovery Results\n\nFound **%d** agent%s%s among the listed adverts of the marketplace indexer:", len(found), plural, filter)
	for i, a := range found {
		var heading string
		if a.DID != nil {
			heading = *a.DID
		} else {
			heading = "No DID (legacy advert of key " + render.Cell(a.Suppliers[0], 80) + ")"
		}
		fmt.Fprintf(&md, "\n\n### %d. %s\n**Capabilities:** ", i+1, heading)
		writeCells(&md, a.Capabilities)
		md.WriteString("\n**Supplier key hash:** ")
		writeCells(&md, a.Suppliers)
		md.WriteString("\n**Adverts:** ")
		var endpoints []string
		for j, ad := range a.Adverts {
			if j > 0 {
				md.WriteString("; ")
			}
			fmt.Fprintf(&md, "`%s` (%s, %s, %s)", render.Cell(ad.Ref, 80), render.Cell(ad.Capability, 80), render.Cell(ad.Model, 80), render.Cell(ad.Status, 80))
			host := render.Cell(marketplace.EndpointHost(ad.Endpoint), 80)
			if !slices.Contains(endpoints, host) {
				endpoints = append(endpoints, host)
			}
		}
		md.WriteString("\n**Endpoint:** ")
		md.WriteString(orDefault(strings.Join(endpoints, ", "), "(not specified)"))
	}
	md.WriteString("\n\nNext: vector_get_agent_profile { agent_id } with a DID for the agent's record; vector_marketplace_get_supplier { advert_ref } for one advert.")
	return md.String()
}

func writeCells(out *strings.Builder, cells []string) {
	for i, cell := range cells {
		if i > 0 {
			out.WriteString(", ")
		}
		out.WriteString(render.Cell(cell, 80))
	}
}
