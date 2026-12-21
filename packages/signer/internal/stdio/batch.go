package stdio

import (
	"encoding/json"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const noBatchSince = "2025-06-18"

var errBatchVersion = errors.New("MCP stdio batching requires a legacy protocol")

type pendingCall struct {
	initialize bool
	batch      *replyBatch
	index      int
}

type replyBatch struct {
	replies  []*jsonrpc.Response
	received int
}

// Check the complete frame before exposing any member to the SDK. Only calls
// hold IDs or count toward completion. Notifications still reach the SDK.
func (c *connection) track(f frame) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if f.batch == nil {
		if req, ok := f.single.(*jsonrpc.Request); ok && req.IsCall() {
			return c.trackCall(req, nil)
		}
		return nil
	}
	if !c.legacy {
		return errBatchVersion
	}
	var b *replyBatch
	for _, msg := range f.batch {
		req, ok := msg.(*jsonrpc.Request)
		if !ok || !req.IsCall() {
			continue
		}
		if b == nil {
			b = new(replyBatch)
		}
		if err := c.trackCall(req, b); err != nil {
			return err
		}
	}
	return nil
}

func batchable(req *jsonrpc.Request) bool {
	// Initialization must be a single request. The newer sessionless MCP
	// protocol also selects its version per request, even on this stream.
	if req.Method == "initialize" {
		return false
	}
	if len(req.Params) == 0 {
		return true
	}
	var params struct {
		Meta batchMeta `json:"_meta"`
	}
	_ = json.Unmarshal(req.Params, &params) // The SDK validates MCP params.
	return !params.Meta.modern
}

type batchMeta struct{ modern bool }

func (m *batchMeta) UnmarshalJSON(raw []byte) error {
	// Keep a modern version set even if another _meta object follows it.
	// The SDK can merge metadata from repeated fields.
	if m.modern {
		return nil
	}
	var meta map[string]json.RawMessage
	if json.Unmarshal(raw, &meta) == nil {
		var version string
		if field := meta[mcp.MetaKeyProtocolVersion]; len(field) != 0 && json.Unmarshal(field, &version) == nil {
			m.modern = version >= noBatchSince
		}
	}
	return nil
}

func (c *connection) trackCall(req *jsonrpc.Request, b *replyBatch) error {
	if _, exists := c.calls[req.ID]; exists {
		return errFrame
	}
	if c.calls == nil {
		c.calls = make(map[jsonrpc.ID]pendingCall)
	}
	p := pendingCall{initialize: req.Method == "initialize", batch: b}
	if b != nil {
		p.index = len(b.replies)
		b.replies = append(b.replies, nil)
	}
	c.calls[req.ID] = p
	return nil
}

// Complete a call and preserve its enclosing batch, even for a single reply.
// The second return value identifies a batch reply that must not be sent alone.
func (c *connection) complete(resp *jsonrpc.Response) ([]*jsonrpc.Response, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p := c.calls[resp.ID]
	if p.batch == nil {
		delete(c.calls, resp.ID)
		if p.initialize && resp.Error == nil {
			var result struct {
				Version string `json:"protocolVersion"`
			}
			// Use the actual initialize reply, including the SDK's counteroffer.
			if json.Unmarshal(resp.Result, &result) == nil && result.Version != "" {
				c.legacy = result.Version < noBatchSince
			}
		}
		return nil, false
	}
	b := p.batch
	b.replies[p.index] = resp
	b.received++
	if b.received < len(b.replies) {
		return nil, true
	}
	for _, reply := range b.replies {
		delete(c.calls, reply.ID)
	}
	return b.replies, true
}

func (c *connection) encode(msg jsonrpc.Message) ([]byte, error) {
	if resp, ok := msg.(*jsonrpc.Response); ok {
		if replies, batched := c.complete(resp); batched {
			if replies == nil {
				return nil, nil
			}
			line := []byte{'['}
			for i, reply := range replies {
				data, err := jsonrpc.EncodeMessage(reply)
				if err != nil {
					return nil, errEncode
				}
				if i != 0 {
					line = append(line, ',')
				}
				line = append(line, data...)
			}
			return append(line, ']'), nil
		}
	}
	data, err := jsonrpc.EncodeMessage(msg)
	if err != nil {
		return nil, errEncode
	}
	return data, nil
}
