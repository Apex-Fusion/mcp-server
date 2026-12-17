package server

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Apex-Fusion/mcp-server/hosted/contract"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	version      = "3.0.0"
	sessionID    = "Mcp-Session-Id"
	protoVersion = "Mcp-Protocol-Version"
	maxBodyBytes = 131_072

	// The transport passes HTTP headers to the SDK handler in RequestExtra.
	// Replace this key on our private request copy; it is not a client API.
	requestKey = "X-Vector-Internal-Request"
)

var versions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// Handler returns one MCP text block. An error marks that block as a tool error.
type Handler func(context.Context, json.RawMessage) (string, error)

type service struct {
	config   settings
	sdk      *mcp.Server
	sessions sessions
	limiter  limiter
	serial   atomic.Uint64
	requests sync.Map // request key -> *quotaWriter, only while that HTTP request is open
}

// New constructs a stateful Streamable HTTP handler. It does not listen on a port.
func New(getenv func(string) string, handlers map[string]Handler) (http.Handler, error) {
	config, err := loadSettings(getenv)
	if err != nil {
		return nil, err
	}
	var schema map[string]struct {
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"inputSchema"`
	}
	if err := json.Unmarshal(contract.ToolSchemas, &schema); err != nil {
		return nil, fmt.Errorf("read tool schemas: %w", err)
	}

	s := &service{
		config: config,
		sdk: mcp.NewServer(&mcp.Implementation{Name: "vector-mcp-server", Version: version}, &mcp.ServerOptions{
			Capabilities:              &mcp.ServerCapabilities{},
			SupportedProtocolVersions: versions,
		}),
		sessions: sessions{
			byID: make(map[string]*session), byOwner: make(map[string]*list.List),
			cap: config.cap, idle: config.idle, interval: config.sweep,
		},
		limiter: limiter{limit: config.rate, byOwner: make(map[string]*list.Element)},
	}
	for name, handler := range handlers {
		entry, ok := schema[name]
		if !ok || len(entry.InputSchema) == 0 {
			return nil, fmt.Errorf("no input schema for tool %q", name)
		}
		if handler == nil {
			return nil, fmt.Errorf("no handler for tool %q", name)
		}
		// Use RawMessage for the advertised schema and the handler arguments.
		// The SDK validates before the tool's quota check, as the TS SDK does.
		mcp.AddTool(s.sdk, &mcp.Tool{Name: name, Description: entry.Description, InputSchema: entry.InputSchema},
			func(ctx context.Context, req *mcp.CallToolRequest, _ json.RawMessage) (*mcp.CallToolResult, any, error) {
				return s.callTool(ctx, req, handler), nil, nil
			})
	}
	return s, nil
}

func (s *service) callTool(ctx context.Context, req *mcp.CallToolRequest, handler Handler) *mcp.CallToolResult {
	session := ctx.Value(sessionKey{}).(*session)
	var w *quotaWriter
	if v, ok := s.requests.Load(req.Extra.Header.Get(requestKey)); ok {
		w = v.(*quotaWriter)
	}
	a := s.limiter.check(session.identity, w)
	if a.waitMS > 0 {
		return textResult(fmt.Sprintf("Rate limit exceeded. Retry after %dms.", a.waitMS), false)
	}
	text, err := handler(ctx, req.Params.Arguments)
	if text == "" && err != nil {
		text = err.Error()
	}
	return textResult(text, err != nil)
}

func textResult(text string, failed bool) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, IsError: failed}
}

func (s *service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, mcp-session-id, mcp-protocol-version, last-event-id")
	h.Set("Access-Control-Expose-Headers", "mcp-session-id, "+headerLimit+", "+headerRemain+", "+headerReset+", "+headerRetry)

	path := r.URL.EscapedPath()
	switch {
	case r.Method == http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
	case path == "/health" && r.Method == http.MethodGet:
		h.Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","version":"`+version+`"}`)
	case path == "/mcp":
		s.serveMCP(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "Not found")
	}
}

func (s *service) serveMCP(w http.ResponseWriter, r *http.Request) {
	identity, refusal := s.config.identity(r)
	if refusal != "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
		plain(w, http.StatusUnauthorized, refusal)
		return
	}
	var session *session
	if id := r.Header.Get(sessionID); id != "" {
		var foreign bool
		session, foreign = s.sessions.lookup(id, identity)
		if foreign {
			plain(w, http.StatusForbidden, "This session belongs to a different identity.")
			return
		}
		if session == nil {
			plain(w, http.StatusNotFound, "Session not found")
			return
		}
	} else if r.Method != http.MethodPost {
		plain(w, http.StatusBadRequest, "Missing mcp-session-id header")
		return
	}

	switch r.Method {
	case http.MethodPost:
		s.servePost(w, r, identity, session)
	case http.MethodGet:
		if !accepts(r, "text/event-stream") {
			rpcError(w, http.StatusNotAcceptable, -32000, "Not Acceptable: Client must accept text/event-stream")
			return
		}
		if checkVersion(w, r) {
			session.transport.ServeHTTP(w, r)
		}
	case http.MethodDelete:
		if checkVersion(w, r) {
			s.sessions.remove(session)
			w.WriteHeader(http.StatusOK)
		}
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		rpcError(w, http.StatusMethodNotAllowed, -32000, "Method not allowed.")
	}
}

func (s *service) servePost(w http.ResponseWriter, r *http.Request, identity string, session *session) {
	body, ok := readPOST(w, r)
	if !ok {
		return
	}
	if session == nil {
		s.sessions.evictAtCap(identity)
	}
	if !accepts(r, "application/json") || !accepts(r, "text/event-stream") {
		rpcError(w, http.StatusNotAcceptable, -32000, "Not Acceptable: Client must accept both application/json and text/event-stream")
		return
	}
	if !strings.Contains(r.Header.Get("Content-Type"), "application/json") {
		rpcError(w, http.StatusUnsupportedMediaType, -32000, "Unsupported Media Type: Content-Type must be application/json")
		return
	}

	body = bytes.TrimLeft(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")), " \t\r\n")
	shape, err := requestShape(body)
	if err != nil {
		message := "Parse error: Invalid JSON-RPC message"
		if !json.Valid(body) {
			message = "Parse error: Invalid JSON"
		}
		rpcError(w, http.StatusBadRequest, jsonrpc.CodeParseError, message)
		return
	}

	if shape.initialize && session != nil {
		rpcError(w, http.StatusBadRequest, jsonrpc.CodeInvalidRequest, "Invalid Request: Server already initialized")
		return
	}
	if shape.initialize && shape.count != 1 {
		rpcError(w, http.StatusBadRequest, jsonrpc.CodeInvalidRequest, "Invalid Request: Only one initialization request is allowed per request")
		return
	}
	if session == nil {
		if !shape.initialize {
			rpcError(w, http.StatusBadRequest, -32000, "Bad Request: Server not initialized")
			return
		}
		session, err = s.sessions.open(s.sdk, identity)
		if err != nil {
			rpcError(w, http.StatusInternalServerError, jsonrpc.CodeInternalError, "Failed to open MCP session")
			return
		}
		defer func() {
			if session.sdk.InitializeParams() == nil {
				s.sessions.remove(session)
			}
		}()
	} else if !checkVersion(w, r) {
		return
	}

	// The SDK consumes the bounded body and owns JSON-RPC dispatch and SSE.
	r = r.WithContext(r.Context())
	r.Body = io.NopCloser(bytes.NewReader(body))
	if shape.tool {
		key := strconv.FormatUint(s.serial.Add(1), 10)
		r.Header = r.Header.Clone()
		r.Header.Set(requestKey, key)
		qw := &quotaWriter{ResponseWriter: w}
		s.requests.Store(key, qw)
		defer s.requests.Delete(key)
		w = qw
	}
	session.transport.ServeHTTP(w, r)
}

func accepts(r *http.Request, mediaType string) bool {
	for _, value := range r.Header.Values("Accept") {
		if strings.Contains(value, mediaType) {
			return true
		}
	}
	return false
}

func checkVersion(w http.ResponseWriter, r *http.Request) bool {
	p := r.Header.Get(protoVersion)
	if p == "" || slices.Contains(versions, p) {
		return true
	}
	rpcError(w, http.StatusBadRequest, -32000, fmt.Sprintf("Bad Request: Unsupported protocol version: %s (supported versions: %s)", p, strings.Join(versions, ", ")))
	return false
}

func readPOST(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.ContentLength <= maxBodyBytes {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		if err == nil {
			return body, true
		}
		var sizeErr *http.MaxBytesError
		if !errors.As(err, &sizeErr) {
			panic(http.ErrAbortHandler)
		}
	}
	w.Header().Set("Connection", "close")
	rpcError(w, http.StatusRequestEntityTooLarge, -32000, fmt.Sprintf("The request body is larger than the limit of %d bytes.", maxBodyBytes))
	return nil, false
}

type postShape struct {
	count      int
	initialize bool
	tool       bool
}

func requestShape(body []byte) (postShape, error) {
	var shape postShape
	add := func(raw []byte) error {
		msg, err := jsonrpc.DecodeMessage(raw)
		if err != nil {
			return err
		}
		shape.count++
		if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() {
			shape.initialize = shape.initialize || req.Method == "initialize"
			shape.tool = shape.tool || req.Method == "tools/call"
		}
		return nil
	}
	if len(body) == 0 || body[0] != '[' {
		err := add(body)
		return shape, err
	}
	var batch []json.RawMessage
	if err := json.Unmarshal(body, &batch); err != nil {
		return shape, err
	}
	for _, msg := range batch {
		if err := add(msg); err != nil {
			return shape, err
		}
	}
	return shape, nil
}

func plain(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, text)
}

func rpcError(w http.ResponseWriter, status, code int, message string) {
	msg, _ := json.Marshal(message)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","error":{"code":%d,"message":%s},"id":null}`, code, msg)
}
