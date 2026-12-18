package server

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/contract"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	Version      = "3.0.0"
	sessionID    = "Mcp-Session-Id"
	protoVersion = "Mcp-Protocol-Version"
	maxBodyBytes = 131_072
	toolTimeout  = 330 * time.Second
	postTimeout  = toolTimeout + 5*time.Second // Leave time to send the canceled result.

	// The transport passes HTTP headers to the SDK handler in RequestExtra.
	// Replace this key on our private request copy; it is not a client API.
	requestKey = "X-Vector-Internal-Request"
)

var versions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

// Handler returns one MCP text block. An error marks that block as a tool error.
type Handler func(context.Context, json.RawMessage) (string, error)

// QueuePolicy limits how long a tool can wait for a worker. Its expiry
// response must not start a tool, contact a provider or change state.
type QueuePolicy func(json.RawMessage) (time.Duration, func() string)

// Service owns the runtime state of one hosted process.
type Service struct {
	config                 settings
	sdk                    *mcp.Server
	sessions               sessions
	limiter                limiter
	serial                 atomic.Uint64
	requests               sync.Map // request key -> *postQuota, only while that HTTP request is open
	stats                  *observe.Stats
	queuePolicy            map[string]QueuePolicy
	active, pending, posts chan struct{}
	streams                context.Context
	stopStreams            context.CancelFunc
}

// New constructs the handler with an environment lookup such as os.LookupEnv.
// An unset numeric setting uses its default. An explicitly empty value is invalid.
func New(lookupEnv func(string) (string, bool), handlers map[string]Handler, queuePolicy map[string]QueuePolicy) (*Service, error) {
	config, err := loadSettings(lookupEnv)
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

	s := &Service{
		stats: observe.New(), active: make(chan struct{}, 64), pending: make(chan struct{}, 128), posts: make(chan struct{}, 256),
		config: config, queuePolicy: queuePolicy,
		sdk: mcp.NewServer(&mcp.Implementation{Name: "vector-mcp-server", Version: Version}, &mcp.ServerOptions{
			Logger:                    slog.New(slog.DiscardHandler),
			Capabilities:              &mcp.ServerCapabilities{},
			SupportedProtocolVersions: versions,
		}),
		sessions: sessions{
			byID: make(map[string]*session), byOwner: make(map[string]*list.List),
			cap: config.cap, idle: config.idle, interval: config.sweep,
		},
		limiter: limiter{limit: config.rate, byOwner: make(map[string]*list.Element)},
	}
	s.sdk.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if call, ok := req.(*mcp.CallToolRequest); ok && call.Params != nil && handlers[call.Params.Name] == nil {
				if post := s.postFor(call.Extra); post != nil {
					post.finish()
				}
				return textResult("MCP error -32602: Tool "+call.Params.Name+" not found", true), nil
			}
			return next(ctx, method, req)
		}
	})
	for name, handler := range handlers {
		entry, ok := schema[name]
		if !ok || len(entry.InputSchema) == 0 {
			return nil, fmt.Errorf("no input schema for tool %q", name)
		}
		if handler == nil {
			return nil, fmt.Errorf("no handler for tool %q", name)
		}
		args, err := contract.Compile(entry.InputSchema)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		s.sdk.AddTool(&mcp.Tool{Name: name, Description: entry.Description, InputSchema: entry.InputSchema},
			func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return s.callTool(ctx, req, args, handler), nil
			})
	}
	s.streams, s.stopStreams = context.WithCancel(context.Background())
	return s, nil
}

func (s *Service) postFor(extra *mcp.RequestExtra) *postQuota {
	v, ok := s.requests.Load(extra.Header.Get(requestKey))
	if !ok {
		return nil
	}
	return v.(*postQuota)
}

func (s *Service) callTool(ctx context.Context, req *mcp.CallToolRequest, rules *contract.Arguments, handler Handler) (result *mcp.CallToolResult) {
	ctx, call := s.stats.Begin(ctx, req.Params.Name)
	outcome := observe.Failure
	defer func() {
		if recover() != nil {
			// A decoder failure must not copy a request or stack into the log.
			slog.Error("tool aborted", "tool", req.Params.Name)
			result = textResult("Tool execution failed.", true)
			outcome = observe.Failure
		}
		call.Finish(outcome)
	}()
	post := s.postFor(req.Extra)
	if post == nil {
		outcome = observe.Canceled
		return textResult("Request canceled.", true)
	}
	decided := false
	defer func() {
		if !decided {
			post.finish()
		}
	}()
	args, err := rules.Parse(req.Params.Name, req.Params.Arguments)
	if err != nil {
		outcome = observe.Invalid
		return textResult(err.Error(), true)
	}
	// The SDK runs on the session context. Also honor the HTTP carrier and
	// count time in the tool queue against the original deadline.
	ctx, cancel := context.WithDeadline(ctx, observe.Entered(ctx).Add(toolTimeout))
	defer cancel()
	unlink := context.AfterFunc(post.ctx, cancel)
	defer unlink()
	session := ctx.Value(sessionKey{}).(*session)
	a, ok := s.limiter.check(ctx, session.identity, post)
	decided = true
	post.finish()
	if !ok {
		outcome = observe.Canceled
		return textResult("Request canceled.", true)
	}
	if a.waitMS > 0 {
		outcome = observe.Limited
		return textResult(fmt.Sprintf("Rate limit exceeded. Retry after %dms.", a.waitMS), false)
	}
	session.busy.Add(1)
	defer session.busy.Add(-1)
	select {
	case s.active <- struct{}{}:
	default:
		select {
		case s.pending <- struct{}{}:
		default:
			outcome = observe.Busy
			s.stats.Overload.Add(1)
			return textResult("Server busy. No tool started.", true)
		}
		s.stats.Queued.Add(1)
		var expired <-chan time.Time
		var reply func() string
		if limit := s.queuePolicy[req.Params.Name]; limit != nil {
			budget, render := limit(args)
			timer := time.NewTimer(time.Until(observe.Entered(ctx).Add(budget)))
			defer timer.Stop()
			expired, reply = timer.C, render
		}
		select {
		case s.active <- struct{}{}:
		case <-expired:
			s.stats.Queued.Add(-1)
			<-s.pending
			text := reply()
			outcome = observe.OK
			if strings.HasPrefix(text, "Failed to ") {
				outcome = observe.Refusal
			}
			return textResult(text, false)
		case <-ctx.Done():
			s.stats.Queued.Add(-1)
			<-s.pending
			outcome = observe.Canceled
			return textResult("Request canceled.", true)
		}
		s.stats.Queued.Add(-1)
		<-s.pending
	}
	s.stats.Active.Add(1)
	defer func() { s.stats.Active.Add(-1); <-s.active }()
	if ctx.Err() != nil || post.ctx.Err() != nil {
		outcome = observe.Canceled
		return textResult("Request canceled.", true)
	}
	text, err := handler(ctx, args)
	switch {
	case ctx.Err() != nil:
		outcome = observe.Canceled
	case err != nil:
		outcome = observe.Failure
	case strings.HasPrefix(text, "Failed to ") || strings.HasPrefix(text, "Error:"):
		outcome = observe.Refusal
	default:
		outcome = observe.OK
	}
	if text == "" && err != nil {
		text = err.Error()
	}
	return textResult(text, err != nil)
}

func textResult(text string, failed bool) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}, IsError: failed}
}

// Drain ends only standalone GET streams. HTTP shutdown waits for active
// POST responses and never replays their tools.
func (s *Service) Drain() { s.stopStreams() }

// Metrics is served on a separate, private listener.
func (s *Service) Metrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != "/metrics" {
		http.NotFound(w, r)
		return
	}
	s.sessions.mu.Lock()
	count, busy := len(s.sessions.byID), 0
	for _, sess := range s.sessions.byID {
		if sess.busy.Load() > 0 {
			busy++
		}
	}
	s.sessions.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	s.stats.Write(w, busy, count-busy)
}

func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, mcp-session-id, mcp-protocol-version, last-event-id")
	h.Set("Access-Control-Expose-Headers", "mcp-session-id")

	path := r.URL.EscapedPath()
	switch {
	case r.Method == http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
	case path == "/health" && r.Method == http.MethodGet:
		h.Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","version":"`+Version+`"}`)
	case path == "/mcp":
		s.serveMCP(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, "Not found")
	}
}

func (s *Service) serveMCP(w http.ResponseWriter, r *http.Request) {
	identity, refusal := s.config.identity(r)
	if refusal != "" {
		s.stats.AuthErrors.Add(1)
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
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			stop := context.AfterFunc(s.streams, cancel)
			defer stop()
			session.transport.ServeHTTP(w, r.WithContext(ctx))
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

func (s *Service) servePost(w http.ResponseWriter, r *http.Request, identity string, session *session) {
	select {
	case s.posts <- struct{}{}:
		defer func() { <-s.posts }()
	default:
		s.stats.Overload.Add(1)
		plain(w, http.StatusServiceUnavailable, "Server busy. No tool started.")
		return
	}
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
	if shape.duplicate {
		rpcError(w, http.StatusBadRequest, jsonrpc.CodeInvalidRequest, "Invalid Request: Duplicate request ID")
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
		session, err = s.sessions.open(s.sdk, identity, &s.requests)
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
	ctx := r.Context()
	if shape.tools != 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, postTimeout)
		deadline, _ := ctx.Deadline()
		_ = http.NewResponseController(w).SetWriteDeadline(deadline)
		key := strconv.FormatUint(s.serial.Add(1), 10)
		r = r.WithContext(ctx)
		r.Header = r.Header.Clone()
		r.Header.Set(requestKey, key)
		post := &postQuota{w: w, ctx: ctx, conn: session.transport.conn, pending: shape.tools}
		if shape.count > 1 {
			post.ready = make(chan struct{})
		}
		s.requests.Store(key, post)
		defer func() {
			cancel()
			s.requests.Delete(key)
			post.close()
		}()
	} else {
		r = r.WithContext(ctx)
		if len(r.Header.Values(requestKey)) != 0 {
			r.Header = r.Header.Clone()
			r.Header.Del(requestKey)
		}
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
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
	tools      int
	initialize bool
	duplicate  bool
}

func requestShape(body []byte) (postShape, error) {
	var shape postShape
	var ids map[jsonrpc.ID]struct{}
	add := func(raw []byte) error {
		msg, err := jsonrpc.DecodeMessage(raw)
		if err != nil {
			return err
		}
		shape.count++
		if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() {
			shape.initialize = shape.initialize || req.Method == "initialize"
			if req.Method == "tools/call" {
				shape.tools++
			}
			if ids != nil {
				_, found := ids[req.ID]
				shape.duplicate = shape.duplicate || found
				ids[req.ID] = struct{}{}
			}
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
	ids = make(map[jsonrpc.ID]struct{}, len(batch))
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
