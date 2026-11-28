/*
 *  Copyright (c) 2026 Mikhail Knyazhev <markus621@yandex.com>. All rights reserved.
 *  Use of this source code is governed by a BSD 3-Clause license that can be found in the LICENSE file.
 */

// Package client implements a stdlib-only MCP client for modern and legacy
// servers using the transports in this module. It supports request/response
// calls, modern discovery and MRTR, notifications, legacy server-initiated
// sampling/roots/elicitation, and custom requests.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"go.osspkg.com/mcp"
)

const defaultMaxConcurrentHandlers = 8

var (
	// ErrClosed means that the client or its transport has been closed.
	ErrClosed = errors.New("mcp/client: client is closed")
	// ErrNotStarted means that Start must be called before using the client.
	ErrNotStarted = errors.New("mcp/client: client is not started")
	// ErrStarted means that Start was already called.
	ErrStarted = errors.New("mcp/client: client already started")
	// ErrTransportClosed means that the peer closed the transport.
	ErrTransportClosed = errors.New("mcp/client: transport closed")
)

const (
	rpcVersion                = "2.0"
	resourceURIParam          = "uri"
	taskIDParam               = "taskId"
	modernVersion             = "2026-07-28"
	modernResultComplete      = "complete"
	modernResultInputRequired = "input_required"
)

func scannerLimit(limit int64) int {
	maxInt := int64(^uint(0) >> 1)
	if limit > maxInt {
		return int(maxInt)
	}
	return int(limit)
}

func responseLimit(limit int64) int64 {
	if limit == int64(^uint64(0)>>1) {
		return limit
	}
	return limit + 1
}

// Receiver is called for every inbound JSON-RPC message from a transport.
type Receiver func(context.Context, []byte) error

// Transport is the wire contract implemented by the stdio, Streamable HTTP,
// and legacy SSE client transports. Start blocks until the transport closes.
type Transport interface {
	Start(ctx context.Context, receiver Receiver) error
	Send(ctx context.Context, payload []byte) ([]byte, error)
	Close() error
}

type readyTransport interface {
	Ready() <-chan struct{}
}

type startupErrorTransport interface {
	StartupError() error
}

// RPCError is a JSON-RPC error returned by an MCP server.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (err *RPCError) Error() string {
	if err == nil {
		return ""
	}
	if err.Message == "" {
		return fmt.Sprintf("mcp/client: rpc error %d", err.Code)
	}
	return fmt.Sprintf("mcp/client: rpc error %d: %s", err.Code, err.Message)
}

// Implementation identifies the client or server during modern discovery or
// legacy initialization.
type Implementation struct {
	Name        string     `json:"name"`
	Title       string     `json:"title,omitempty"`
	Version     string     `json:"version"`
	Description string     `json:"description,omitempty"`
	WebsiteURL  string     `json:"websiteUrl,omitempty"`
	Icons       []mcp.Icon `json:"icons,omitempty"`
}

// ClientConfig configures a Client's default identity, capabilities, log level,
// and inbound handler concurrency.
type ClientConfig struct {
	Info         Implementation
	Capabilities map[string]any
	// LogLevel asks modern servers to send notifications/message at this
	// minimum severity. Empty leaves log delivery disabled for each request.
	LogLevel mcp.LogLevel
	// MaxConcurrentHandlers bounds simultaneously running server-initiated
	// request and notification handlers. Non-positive values use the default.
	MaxConcurrentHandlers int
}

// InitializeParams are sent in the legacy initialize request.
type InitializeParams struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ClientInfo      Implementation `json:"clientInfo"`
}

// InitializeResult is returned by a server during legacy initialization.
type InitializeResult struct {
	ProtocolVersion string         `json:"protocolVersion"`
	Capabilities    map[string]any `json:"capabilities"`
	ServerInfo      Implementation `json:"serverInfo"`
	Instructions    string         `json:"instructions,omitempty"`
}

// Tool describes an item returned by tools/list. Schema and annotations are
// preserved as JSON so clients can use extensions without losing information.
type Tool struct {
	Name         string         `json:"name"`
	Title        string         `json:"title,omitempty"`
	Description  string         `json:"description,omitempty"`
	InputSchema  map[string]any `json:"inputSchema,omitempty"`
	OutputSchema map[string]any `json:"outputSchema,omitempty"`
	Annotations  map[string]any `json:"annotations,omitempty"`
	Icons        []mcp.Icon     `json:"icons,omitempty"`
	Execution    map[string]any `json:"execution,omitempty"`
}

// ToolsListResult is returned by tools/list.
type ToolsListResult struct {
	ResultType string `json:"resultType,omitempty"`
	Tools      []Tool `json:"tools"`
	NextCursor string `json:"nextCursor,omitempty"`
	TTLMS      int64  `json:"ttlMs,omitempty"`
	CacheScope string `json:"cacheScope,omitempty"`
}

//go:generate go run github.com/mailru/easyjson/easyjson -output_filename=client_easyjson.go client.go

// Content is one MCP content block.
//
//easyjson:json
//nolint:recvcheck // easyjson generates json.Marshaler on a value and json.Unmarshaler on a pointer.
type Content struct {
	Type        string            `json:"type"`
	Text        string            `json:"text,omitempty"`
	Data        string            `json:"data,omitempty"`
	MIMEType    string            `json:"mimeType,omitempty"`
	URL         string            `json:"url,omitempty"`
	URI         string            `json:"uri,omitempty"`
	Name        string            `json:"name,omitempty"`
	Title       string            `json:"title,omitempty"`
	Description string            `json:"description,omitempty"`
	Icons       []mcp.Icon        `json:"icons,omitempty"`
	Annotations map[string]any    `json:"annotations,omitempty"`
	Meta        map[string]any    `json:"_meta,omitempty"`
	Resource    *EmbeddedResource `json:"resource,omitempty"`
}

// EmbeddedResource is a resource carried inside a prompt or tool content block.
type EmbeddedResource struct {
	Resource    ResourceContents `json:"resource"`
	Annotations map[string]any   `json:"annotations,omitempty"`
	Meta        map[string]any   `json:"_meta,omitempty"`
}

// CallToolResult is the result of tools/call.
type CallToolResult struct {
	Content           []Content `json:"content,omitempty"`
	StructuredContent any       `json:"structuredContent,omitempty"`
	IsError           bool      `json:"isError,omitempty"`
}

// CallToolResponse is either an immediate tool result or a task handle.
type CallToolResponse struct {
	ResultType    string               `json:"resultType,omitempty"`
	Result        *CallToolResult      `json:"-"`
	Task          *mcp.Task            `json:"task,omitempty"`
	InputRequired *InputRequiredResult `json:"-"`
}

// InputRequiredResult contains requests the client must fulfill before
// retrying the original operation.
type InputRequiredResult struct {
	InputRequests map[string]mcp.InputRequest `json:"inputRequests,omitempty"`
	RequestState  string                      `json:"requestState,omitempty"`
}

// ToolCallOptions carries legacy task metadata or modern MRTR responses.
type ToolCallOptions struct {
	Task           *mcp.TaskMetadata
	InputResponses map[string]any
	RequestState   string
}

// Resource describes an item returned by resources/list.
type Resource struct {
	URI         string         `json:"uri"`
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description,omitempty"`
	MIMEType    string         `json:"mimeType,omitempty"`
	Icons       []mcp.Icon     `json:"icons,omitempty"`
	Annotations map[string]any `json:"annotations,omitempty"`
	Meta        map[string]any `json:"_meta,omitempty"`
}

// ResourceTemplate describes an item returned by resources/templates/list.
type ResourceTemplate struct {
	URITemplate string         `json:"uriTemplate"`
	Name        string         `json:"name"`
	Title       string         `json:"title,omitempty"`
	Description string         `json:"description,omitempty"`
	MIMEType    string         `json:"mimeType,omitempty"`
	Icons       []mcp.Icon     `json:"icons,omitempty"`
	Annotations map[string]any `json:"annotations,omitempty"`
	Meta        map[string]any `json:"_meta,omitempty"`
}

// ResourcesListResult is returned by resources/list.
type ResourcesListResult struct {
	ResultType string     `json:"resultType,omitempty"`
	Resources  []Resource `json:"resources"`
	NextCursor string     `json:"nextCursor,omitempty"`
	TTLMS      int64      `json:"ttlMs,omitempty"`
	CacheScope string     `json:"cacheScope,omitempty"`
}

// ResourceTemplatesListResult is returned by resources/templates/list.
type ResourceTemplatesListResult struct {
	ResultType        string             `json:"resultType,omitempty"`
	ResourceTemplates []ResourceTemplate `json:"resourceTemplates"`
	NextCursor        string             `json:"nextCursor,omitempty"`
	TTLMS             int64              `json:"ttlMs,omitempty"`
	CacheScope        string             `json:"cacheScope,omitempty"`
}

// ResourceContents contains text or base64-encoded blob resource data.
type ResourceContents struct {
	URI      string         `json:"uri"`
	MIMEType string         `json:"mimeType,omitempty"`
	Text     string         `json:"text,omitempty"`
	Blob     string         `json:"blob,omitempty"`
	Meta     map[string]any `json:"_meta,omitempty"`
}

// ReadResourceResult is returned by resources/read.
type ReadResourceResult struct {
	ResultType    string                      `json:"resultType,omitempty"`
	Contents      []ResourceContents          `json:"contents,omitempty"`
	InputRequests map[string]mcp.InputRequest `json:"inputRequests,omitempty"`
	RequestState  string                      `json:"requestState,omitempty"`
	TTLMS         int64                       `json:"ttlMs,omitempty"`
	CacheScope    string                      `json:"cacheScope,omitempty"`
}

// Prompt describes an item returned by prompts/list.
type Prompt struct {
	Name        string           `json:"name"`
	Title       string           `json:"title,omitempty"`
	Description string           `json:"description,omitempty"`
	Arguments   []PromptArgument `json:"arguments,omitempty"`
	Icons       []mcp.Icon       `json:"icons,omitempty"`
}

// PromptArgument describes one prompt argument.
type PromptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required,omitempty"`
}

// PromptsListResult is returned by prompts/list.
type PromptsListResult struct {
	ResultType string   `json:"resultType,omitempty"`
	Prompts    []Prompt `json:"prompts"`
	NextCursor string   `json:"nextCursor,omitempty"`
	TTLMS      int64    `json:"ttlMs,omitempty"`
	CacheScope string   `json:"cacheScope,omitempty"`
}

// PromptMessage is one message in a prompt result.
type PromptMessage struct {
	Role    string  `json:"role"`
	Content Content `json:"content"`
}

// GetPromptResult is returned by prompts/get.
type GetPromptResult struct {
	ResultType    string                      `json:"resultType,omitempty"`
	Description   string                      `json:"description,omitempty"`
	Messages      []PromptMessage             `json:"messages,omitempty"`
	InputRequests map[string]mcp.InputRequest `json:"inputRequests,omitempty"`
	RequestState  string                      `json:"requestState,omitempty"`
}

// RequestHandler handles a server-initiated JSON-RPC request. Returning an
// error produces a JSON-RPC internal error response to the server.
type RequestHandler func(context.Context, json.RawMessage) (any, error)

// NotificationHandler handles a server notification. Notification errors are
// intentionally not sent back because JSON-RPC notifications have no response.
type NotificationHandler func(context.Context, json.RawMessage) error

type rpcResult struct {
	payload []byte
	err     error
}

type pendingCall struct {
	ch chan rpcResult
}

type inboundMessage struct {
	ctx       context.Context
	id        json.RawMessage
	method    string
	params    json.RawMessage
	isRequest bool
}

// Client is a concurrent-safe MCP JSON-RPC client.
type Client struct {
	transport Transport
	config    ClientConfig

	mu              sync.RWMutex
	started         bool
	closed          bool
	initialized     bool
	modern          bool
	protocolVersion string
	ctx             context.Context
	cancel          context.CancelFunc
	nextID          atomic.Uint64
	pending         map[string]*pendingCall
	requests        map[string]RequestHandler
	notifies        map[string]NotificationHandler
	inbound         chan inboundMessage
	workers         int
	done            chan struct{}
	doneOnce        sync.Once
}

// DiscoverResult describes a server's modern protocol support.
type DiscoverResult struct {
	ResultType        string         `json:"resultType"`
	SupportedVersions []string       `json:"supportedVersions"`
	Capabilities      map[string]any `json:"capabilities"`
	Instructions      string         `json:"instructions,omitempty"`
	Meta              map[string]any `json:"_meta,omitempty"`
	TTLMS             int64          `json:"ttlMs,omitempty"`
	CacheScope        string         `json:"cacheScope,omitempty"`
}

// SubscriptionFilter selects long-lived server notifications.
type SubscriptionFilter struct {
	ToolsListChanged      bool     `json:"toolsListChanged,omitempty"`
	ResourcesListChanged  bool     `json:"resourcesListChanged,omitempty"`
	PromptsListChanged    bool     `json:"promptsListChanged,omitempty"`
	ResourceSubscriptions []string `json:"resourceSubscriptions,omitempty"`
}

// New creates a client with the default identity. Call Start before making
// requests.
func New(transport Transport) (*Client, error) {
	return NewWithConfig(transport, ClientConfig{Info: Implementation{Name: "go-mcp-client", Version: "dev"}})
}

// NewWithConfig creates a client with a custom initialization identity.
func NewWithConfig(transport Transport, config ClientConfig) (*Client, error) {
	if transport == nil {
		return nil, errors.New("mcp/client: nil transport")
	}
	if config.Info.Name == "" {
		config.Info.Name = "go-mcp-client"
	}
	if config.Info.Version == "" {
		config.Info.Version = "dev"
	}
	if config.LogLevel != "" && !validClientLogLevel(config.LogLevel) {
		return nil, fmt.Errorf("mcp/client: invalid log level %q", config.LogLevel)
	}
	if config.MaxConcurrentHandlers <= 0 {
		config.MaxConcurrentHandlers = defaultMaxConcurrentHandlers
	}
	return &Client{transport: transport, config: config, pending: make(map[string]*pendingCall), requests: make(map[string]RequestHandler), notifies: make(map[string]NotificationHandler), inbound: make(chan inboundMessage, config.MaxConcurrentHandlers), workers: config.MaxConcurrentHandlers, done: make(chan struct{})}, nil
}

// Start starts the transport reader and returns immediately. The transport is
// closed when ctx is cancelled or when Close is called.
func (client *Client) Start(ctx context.Context) error { //nolint:contextcheck // the public API accepts the caller's lifecycle context
	if client == nil {
		return ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client.mu.Lock()
	if client.closed {
		client.mu.Unlock()
		return ErrClosed
	}
	if client.started {
		client.mu.Unlock()
		return ErrStarted
	}
	client.started = true
	transportCtx, cancel := context.WithCancel(ctx)
	client.ctx = transportCtx
	client.cancel = cancel
	client.mu.Unlock()
	for range client.workers {
		go client.handleInbound(transportCtx)
	}
	go func() {
		err := client.transport.Start(transportCtx, client.receive)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			client.fail(ErrTransportClosed)
			return
		}
		client.fail(err)
	}()
	if ready, ok := client.transport.(readyTransport); ok {
		readyCh := ready.Ready()
		if readyCh == nil {
			return nil
		}
		select {
		case <-readyCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if startup, ok := client.transport.(startupErrorTransport); ok {
		if err := startup.StartupError(); err != nil {
			client.fail(err)
			return err
		}
	}
	return nil
}

// Close closes the transport and rejects outstanding calls.
func (client *Client) Close() error {
	if client == nil {
		return nil
	}
	client.mu.Lock()
	if client.closed {
		client.mu.Unlock()
		return nil
	}
	client.closed = true
	if client.cancel != nil {
		client.cancel()
	}
	for key, call := range client.pending {
		call.ch <- rpcResult{err: ErrClosed}
		delete(client.pending, key)
	}
	client.doneOnce.Do(func() { close(client.done) })
	client.mu.Unlock()
	return client.transport.Close()
}

func (client *Client) fail(err error) {
	if err == nil {
		err = ErrTransportClosed
	}
	client.mu.Lock()
	if client.closed {
		client.mu.Unlock()
		return
	}
	client.closed = true
	for key, call := range client.pending {
		call.ch <- rpcResult{err: err}
		delete(client.pending, key)
	}
	client.doneOnce.Do(func() { close(client.done) })
	client.mu.Unlock()
}

func (client *Client) ready() error {
	if client == nil {
		return ErrClosed
	}
	client.mu.RLock()
	defer client.mu.RUnlock()
	if client.closed {
		return ErrClosed
	}
	if !client.started {
		return ErrNotStarted
	}
	return nil
}

// OnRequest registers a handler for a legacy server-initiated request such as
// sampling/createMessage, roots/list, or elicitation/create. Modern servers
// request client input through MRTR results instead.
func (client *Client) OnRequest(method string, handler RequestHandler) error {
	if method == "" || handler == nil {
		return errors.New("mcp/client: method and handler are required")
	}
	client.mu.Lock()
	client.requests[method] = handler
	client.mu.Unlock()
	return nil
}

// OnNotification registers a handler for server notifications such as
// notifications/progress, notifications/message, and list_changed events.
func (client *Client) OnNotification(method string, handler NotificationHandler) error {
	if method == "" || handler == nil {
		return errors.New("mcp/client: method and handler are required")
	}
	client.mu.Lock()
	client.notifies[method] = handler
	client.mu.Unlock()
	return nil
}

// Discover probes a server for modern protocol support. On success, subsequent
// requests automatically carry 2026-07-28 per-request metadata.
func (client *Client) Discover(ctx context.Context) (DiscoverResult, error) {
	if err := client.ready(); err != nil {
		return DiscoverResult{}, err
	}
	if _, legacySSE := client.transport.(*SSETransport); legacySSE {
		return DiscoverResult{}, errors.New("mcp/client: server discovery is unavailable on the legacy HTTP+SSE transport")
	}
	client.mu.RLock()
	info, capabilities, logLevel := client.config.Info, client.config.Capabilities, client.config.LogLevel
	client.mu.RUnlock()
	params, err := addRequestMetadata(map[string]any{}, info, capabilities, logLevel)
	if err != nil {
		return DiscoverResult{}, err
	}
	payload, err := client.CallRaw(ctx, "server/discover", params)
	if err != nil {
		return DiscoverResult{}, err
	}
	payload, err = normalizeModernResult(payload, "server/discover")
	if err != nil {
		return DiscoverResult{}, err
	}
	var result DiscoverResult
	if err := json.Unmarshal(payload, &result); err != nil {
		return DiscoverResult{}, err
	}
	if result.ResultType != modernResultComplete || !containsString(result.SupportedVersions, modernVersion) {
		return DiscoverResult{}, errors.New("mcp/client: server discovery did not advertise 2026-07-28")
	}
	client.mu.Lock()
	client.modern = true
	client.protocolVersion = modernVersion
	client.mu.Unlock()
	return result, nil
}

// Connect negotiates the newest supported protocol era, falling back to the
// legacy initialize handshake when server/discover is not supported.
func (client *Client) Connect(ctx context.Context) error { //nolint:nestif // modern discovery and legacy fallback are transport-specific ordered negotiation
	if _, legacySSE := client.transport.(*SSETransport); legacySSE {
		_, err := client.Initialize(ctx, InitializeParams{})
		return err
	}
	_, err := client.Discover(ctx)
	if err == nil {
		return nil
	}
	var rpcErr *RPCError
	_, isHTTP := client.transport.(*HTTPTransport)
	//nolint:nestif // recognized protocol errors have ordered compatibility fallbacks
	if errors.As(err, &rpcErr) {
		if rpcErr.Code == -32022 {
			var versions struct {
				Supported []string `json:"supported"`
			}
			if json.Unmarshal(rpcErr.Data, &versions) == nil && containsString(versions.Supported, "2025-11-25") {
				_, err = client.Initialize(ctx, InitializeParams{})
				return err
			}
			return err
		}
		// Only protocol-defined modern errors establish that an HTTP endpoint
		// speaks the per-request metadata era. An older Streamable HTTP server
		// can answer the discovery probe with method-not-found; the protocol
		// requires clients to treat that as a legacy server and initialize it.
		if isModernProtocolError(rpcErr.Code) {
			return err
		}
	} else if isHTTP {
		// The compatibility probe is a POST. A legacy Streamable HTTP server
		// commonly rejects it with 400 because initialize has not created a
		// session yet. Other transport failures (including 403) must be surfaced.
		var statusErr *httpStatusError
		if !errors.As(err, &statusErr) || statusErr.code != http.StatusBadRequest {
			return err
		}
	}
	_, err = client.Initialize(ctx, InitializeParams{})
	return err
}

func isModernProtocolError(code int) bool {
	switch code {
	case -32020, -32021, -32022:
		return true
	default:
		return false
	}
}

func addRequestMetadata(params any, info Implementation, capabilities map[string]any, logLevel mcp.LogLevel) (map[string]any, error) {
	payload, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(payload, &result); err != nil || result == nil {
		return nil, errors.New("mcp/client: request parameters must be an object")
	}
	meta, ok := result["_meta"].(map[string]any)
	if _, exists := result["_meta"]; exists && !ok {
		return nil, errors.New("mcp/client: _meta must be an object")
	}
	if meta == nil {
		meta = map[string]any{}
	}
	meta["io.modelcontextprotocol/protocolVersion"] = modernVersion
	meta["io.modelcontextprotocol/clientInfo"] = info
	if capabilities == nil {
		capabilities = map[string]any{}
	}
	meta["io.modelcontextprotocol/clientCapabilities"] = capabilities
	if logLevel != "" {
		meta["io.modelcontextprotocol/logLevel"] = logLevel
	}
	result["_meta"] = meta
	return result, nil
}

func validClientLogLevel(level mcp.LogLevel) bool {
	switch level {
	case mcp.LogLevelDebug, mcp.LogLevelInfo, mcp.LogLevelNotice, mcp.LogLevelWarning, mcp.LogLevelError, mcp.LogLevelCritical, mcp.LogLevelAlert, mcp.LogLevelEmergency:
		return true
	default:
		return false
	}
}

func unsupportedModernClientNotification(method string) bool {
	switch method {
	case "notifications/initialized", "notifications/roots/list_changed", "notifications/elicitation/complete", "notifications/progress", "notifications/message", "notifications/tools/list_changed", "notifications/resources/list_changed", "notifications/prompts/list_changed", "notifications/resources/updated", "notifications/subscriptions/acknowledged":
		return true
	default:
		return false
	}
}

func containsString(items []string, value string) bool {
	for _, item := range items {
		if item == value {
			return true
		}
	}
	return false
}

// Call performs a JSON-RPC request and decodes its result into result. A nil
// params value is encoded as an empty object, as required by MCP methods.
func (client *Client) Call(ctx context.Context, method string, params, result any) error {
	payload, err := client.CallRaw(ctx, method, params)
	if err != nil {
		return err
	}
	if result == nil || len(payload) == 0 {
		return nil
	}
	return json.Unmarshal(payload, result)
}

// CallRaw performs a JSON-RPC request and returns the raw result JSON.
func (client *Client) CallRaw(ctx context.Context, method string, params any) ([]byte, error) { //nolint:contextcheck // request context is intentionally caller-owned
	if err := client.ready(); err != nil {
		return nil, err
	}
	if method == "" {
		return nil, errors.New("mcp/client: empty method")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	id := fmt.Sprintf("c-%d", client.nextID.Add(1))
	if params == nil {
		params = map[string]any{}
	}
	client.mu.RLock()
	modern := client.modern
	capabilities := client.config.Capabilities
	info := client.config.Info
	logLevel := client.config.LogLevel
	client.mu.RUnlock()
	if modern { //nolint:nestif // each modern client notification has a transport-specific disposition
		var err error
		params, err = addRequestMetadata(params, info, capabilities, logLevel)
		if err != nil {
			return nil, err
		}
	}
	payload, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      string `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{rpcVersion, id, method, params})
	if err != nil {
		return nil, err
	}
	call := &pendingCall{ch: make(chan rpcResult, 1)}
	client.mu.Lock()
	if client.closed {
		client.mu.Unlock()
		return nil, ErrClosed
	}
	client.pending[id] = call
	client.mu.Unlock()
	direct, err := client.transport.Send(ctx, payload)
	if err != nil {
		client.removePending(id)
		return nil, err
	}
	if len(direct) > 0 {
		_ = client.receive(ctx, direct)
	}
	select {
	case result := <-call.ch:
		client.mu.RLock()
		modern := client.modern
		client.mu.RUnlock()
		if result.err == nil && modern {
			var err error
			result.payload, err = normalizeModernResult(result.payload, method)
			if err != nil {
				return nil, err
			}
		}
		return result.payload, result.err
	case <-ctx.Done():
		client.removePending(id)
		go client.notifyCancellation(id, ctx.Err()) //nolint:gosec // cancellation notification must outlive the canceled request
		return nil, ctx.Err()
	}
}

func normalizeModernResult(payload []byte, method string) ([]byte, error) {
	var result map[string]json.RawMessage
	if err := json.Unmarshal(payload, &result); err != nil || result == nil {
		return nil, errors.New("mcp/client: modern result must be an object")
	}
	rawType, exists := result["resultType"]
	resultType := modernResultComplete
	if exists {
		if err := json.Unmarshal(rawType, &resultType); err != nil || resultType == "" {
			return nil, errors.New("mcp/client: modern result has an invalid resultType")
		}
	} else {
		result["resultType"] = json.RawMessage(`"complete"`)
	}
	if resultType != modernResultComplete && resultType != modernResultInputRequired {
		return nil, errors.New("mcp/client: modern result has an unsupported resultType")
	}
	if resultType == modernResultInputRequired && method != "tools/call" && method != "resources/read" && method != "prompts/get" {
		return nil, fmt.Errorf("mcp/client: input_required is invalid for %s", method)
	}
	if !exists {
		return json.Marshal(result)
	}
	return payload, nil
}

func (client *Client) notifyCancellation(id string, cause error) {
	client.mu.RLock()
	modern := client.modern
	capabilities := client.config.Capabilities
	info := client.config.Info
	logLevel := client.config.LogLevel
	client.mu.RUnlock()
	//nolint:nestif // modern client notifications have transport-specific rules
	if modern {
		if _, isHTTP := client.transport.(*HTTPTransport); isHTTP {
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	params := map[string]any{"requestId": id, "reason": cause.Error()}
	if modern {
		var err error
		params, err = addRequestMetadata(params, info, capabilities, logLevel)
		if err != nil {
			return
		}
	}
	payload, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
	}{rpcVersion, "notifications/cancelled", params})
	if err == nil {
		_, _ = client.transport.Send(ctx, payload)
	}
}

// Notify sends a JSON-RPC notification.
func (client *Client) Notify(ctx context.Context, method string, params any) error { //nolint:contextcheck,nestif // request context is caller-owned; modern notifications have transport-specific rules
	if err := client.ready(); err != nil {
		return err
	}
	if method == "" {
		return errors.New("mcp/client: empty method")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if params == nil {
		params = map[string]any{}
	}
	client.mu.RLock()
	modern := client.modern
	capabilities := client.config.Capabilities
	info := client.config.Info
	logLevel := client.config.LogLevel
	client.mu.RUnlock()
	//nolint:nestif // modern notification validation is an ordered protocol check
	if modern {
		if unsupportedModernClientNotification(method) {
			return fmt.Errorf("mcp/client: %s is not a client notification in the modern core protocol", method)
		}
		if method == "notifications/cancelled" {
			if _, isHTTP := client.transport.(*HTTPTransport); isHTTP {
				return errors.New("mcp/client: modern Streamable HTTP cancellation closes the response stream")
			}
		}
		var err error
		params, err = addRequestMetadata(params, info, capabilities, logLevel)
		if err != nil {
			return err
		}
	}
	payload, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params,omitempty"`
	}{rpcVersion, method, params})
	if err != nil {
		return err
	}
	direct, err := client.transport.Send(ctx, payload)
	if err == nil && len(direct) > 0 {
		_ = client.receive(ctx, direct)
	}
	return err
}

// Initialize performs the legacy MCP handshake and sends the required
// notifications/initialized notification after a successful response.
func (client *Client) Initialize(ctx context.Context, params InitializeParams) (InitializeResult, error) {
	client.mu.RLock()
	defaults := client.config
	modern := client.modern
	client.mu.RUnlock()
	if modern {
		return InitializeResult{}, errors.New("mcp/client: initialize is only available for legacy protocol servers")
	}
	if params.ProtocolVersion == "" {
		params.ProtocolVersion = "2025-11-25"
	}
	if params.Capabilities == nil {
		params.Capabilities = defaults.Capabilities
		if params.Capabilities == nil {
			params.Capabilities = map[string]any{}
		}
	}
	if params.ClientInfo.Name == "" {
		params.ClientInfo = defaults.Info
	}
	var result InitializeResult
	if err := client.Call(ctx, "initialize", params, &result); err != nil {
		return InitializeResult{}, err
	}
	if err := client.Notify(ctx, "notifications/initialized", map[string]any{}); err != nil {
		return InitializeResult{}, err
	}
	client.mu.Lock()
	client.initialized = true
	client.mu.Unlock()
	return result, nil
}

// Ping checks whether a legacy server is responsive. Modern MCP has no ping
// method in its core protocol.
func (client *Client) Ping(ctx context.Context) error {
	client.mu.RLock()
	modern := client.modern
	client.mu.RUnlock()
	if modern {
		return errors.New("mcp/client: ping is not part of the modern core protocol")
	}
	return client.Call(ctx, "ping", nil, &struct{}{})
}

// Listen opens a modern subscriptions/listen stream and returns when the
// server closes it or the supplied context is cancelled.
func (client *Client) Listen(ctx context.Context, filter SubscriptionFilter) error {
	client.mu.RLock()
	modern := client.modern
	client.mu.RUnlock()
	if !modern {
		return errors.New("mcp/client: subscriptions/listen requires modern protocol discovery")
	}
	return client.Call(ctx, "subscriptions/listen", map[string]any{"notifications": filter}, &struct{}{})
}

// ListTools lists the server's tools.
func (client *Client) ListTools(ctx context.Context) (ToolsListResult, error) {
	var result ToolsListResult
	if err := client.Call(ctx, "tools/list", nil, &result); err != nil {
		return ToolsListResult{}, err
	}
	client.mu.RLock()
	modern := client.modern
	client.mu.RUnlock()
	if transport, ok := client.transport.(*HTTPTransport); ok && modern {
		result.Tools = transport.cacheToolDefinitions(result.Tools)
	}
	return result, nil
}

// CallTool invokes a tool. If task is non-nil, the server may return a durable
// task handle instead of an immediate result.
func (client *Client) CallTool(ctx context.Context, name string, arguments any, task *mcp.TaskMetadata) (CallToolResponse, error) {
	return client.CallToolWithInputs(ctx, name, arguments, ToolCallOptions{Task: task})
}

// CallToolWithInputs invokes a tool and echoes MRTR responses and requestState
// from a previous InputRequiredResult when retrying it.
func (client *Client) CallToolWithInputs(ctx context.Context, name string, arguments any, options ToolCallOptions) (CallToolResponse, error) {
	client.mu.RLock()
	modern := client.modern
	client.mu.RUnlock()
	if modern && options.Task != nil {
		return CallToolResponse{}, errors.New("mcp/client: legacy task metadata is unavailable in modern MCP; the Tasks extension is not implemented")
	}
	if transport, ok := client.transport.(*HTTPTransport); ok && modern && !transport.hasToolDefinitions() {
		if _, err := client.ListTools(ctx); err != nil {
			return CallToolResponse{}, err
		}
	}
	params := map[string]any{"name": name}
	if arguments != nil {
		params["arguments"] = arguments
	}
	if options.Task != nil {
		params["task"] = options.Task
	}
	if len(options.InputResponses) > 0 {
		params["inputResponses"] = options.InputResponses
	}
	if options.RequestState != "" {
		params["requestState"] = options.RequestState
	}
	raw, err := client.CallRaw(ctx, "tools/call", params)
	if err != nil {
		var rpcErr *RPCError
		client.mu.RLock()
		modern := client.modern
		client.mu.RUnlock()
		if modern && isHTTPClientTransport(client.transport) && errors.As(err, &rpcErr) && rpcErr.Code == -32020 {
			if _, refreshErr := client.ListTools(ctx); refreshErr == nil {
				raw, err = client.CallRaw(ctx, "tools/call", params)
			}
		}
	}
	if err != nil {
		return CallToolResponse{}, err
	}
	var envelope struct {
		ResultType        string                      `json:"resultType"`
		Task              *mcp.Task                   `json:"task"`
		Content           []Content                   `json:"content"`
		StructuredContent any                         `json:"structuredContent"`
		IsError           bool                        `json:"isError"`
		InputRequests     map[string]mcp.InputRequest `json:"inputRequests"`
		RequestState      string                      `json:"requestState"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return CallToolResponse{}, err
	}
	resultType := envelope.ResultType
	if resultType == "" {
		resultType = modernResultComplete
	}
	response := CallToolResponse{ResultType: resultType, Task: envelope.Task}
	if envelope.ResultType == modernResultInputRequired {
		response.InputRequired = &InputRequiredResult{InputRequests: envelope.InputRequests, RequestState: envelope.RequestState}
	} else if envelope.Task == nil {
		response.Result = &CallToolResult{Content: envelope.Content, StructuredContent: envelope.StructuredContent, IsError: envelope.IsError}
	}
	return response, nil
}

func isHTTPClientTransport(transport Transport) bool {
	_, ok := transport.(*HTTPTransport)
	return ok
}

// ListResources lists static resources.
func (client *Client) ListResources(ctx context.Context) (ResourcesListResult, error) {
	var result ResourcesListResult
	if err := client.Call(ctx, "resources/list", nil, &result); err != nil {
		return ResourcesListResult{}, err
	}
	return result, nil
}

// ListResourceTemplates lists URI templates.
func (client *Client) ListResourceTemplates(ctx context.Context) (ResourceTemplatesListResult, error) {
	var result ResourceTemplatesListResult
	if err := client.Call(ctx, "resources/templates/list", nil, &result); err != nil {
		return ResourceTemplatesListResult{}, err
	}
	return result, nil
}

// ReadResource reads a resource by URI.
func (client *Client) ReadResource(ctx context.Context, uri string) (ReadResourceResult, error) {
	return client.ReadResourceWithInputs(ctx, uri, nil, "")
}

// ReadResourceWithInputs retries a resource read with MRTR responses from a
// previous response and its opaque requestState.
func (client *Client) ReadResourceWithInputs(ctx context.Context, uri string, inputResponses map[string]any, requestState string) (ReadResourceResult, error) {
	params := map[string]any{resourceURIParam: uri}
	if len(inputResponses) > 0 {
		params["inputResponses"] = inputResponses
	}
	if requestState != "" {
		params["requestState"] = requestState
	}
	var result ReadResourceResult
	if err := client.Call(ctx, "resources/read", params, &result); err != nil {
		return ReadResourceResult{}, err
	}
	return result, nil
}

// SubscribeResource subscribes to resource update notifications in legacy mode.
func (client *Client) SubscribeResource(ctx context.Context, uri string) error {
	return client.Call(ctx, "resources/subscribe", map[string]any{resourceURIParam: uri}, &struct{}{})
}

// UnsubscribeResource removes a legacy resource subscription.
func (client *Client) UnsubscribeResource(ctx context.Context, uri string) error {
	return client.Call(ctx, "resources/unsubscribe", map[string]any{resourceURIParam: uri}, &struct{}{})
}

// ListPrompts lists prompts exposed by the server.
func (client *Client) ListPrompts(ctx context.Context) (PromptsListResult, error) {
	var result PromptsListResult
	if err := client.Call(ctx, "prompts/list", nil, &result); err != nil {
		return PromptsListResult{}, err
	}
	return result, nil
}

// GetPrompt renders a prompt with arguments.
func (client *Client) GetPrompt(ctx context.Context, name string, arguments map[string]string) (GetPromptResult, error) {
	return client.GetPromptWithInputs(ctx, name, arguments, nil, "")
}

// GetPromptWithInputs retries a prompt request with MRTR responses from a
// previous response and its opaque requestState.
func (client *Client) GetPromptWithInputs(ctx context.Context, name string, arguments map[string]string, inputResponses map[string]any, requestState string) (GetPromptResult, error) {
	params := map[string]any{"name": name, "arguments": arguments}
	if len(inputResponses) > 0 {
		params["inputResponses"] = inputResponses
	}
	if requestState != "" {
		params["requestState"] = requestState
	}
	var result GetPromptResult
	if err := client.Call(ctx, "prompts/get", params, &result); err != nil {
		return GetPromptResult{}, err
	}
	return result, nil
}

// SetLogLevel changes the logging level for a legacy server. Modern clients
// configure log delivery per request through ClientConfig.LogLevel.
func (client *Client) SetLogLevel(ctx context.Context, level mcp.LogLevel) error {
	return client.Call(ctx, "logging/setLevel", map[string]any{"level": level}, &struct{}{})
}

// GetTask returns durable task state.
func (client *Client) GetTask(ctx context.Context, taskID string) (mcp.Task, error) {
	var result mcp.Task
	if err := client.Call(ctx, "tasks/get", map[string]any{taskIDParam: taskID}, &result); err != nil {
		return mcp.Task{}, err
	}
	return result, nil
}

// GetTaskResultRaw returns the raw result retained by a durable task.
func (client *Client) GetTaskResultRaw(ctx context.Context, taskID string) ([]byte, error) {
	return client.CallRaw(ctx, "tasks/result", map[string]any{taskIDParam: taskID})
}

// GetTaskResult decodes a durable task result into result.
func (client *Client) GetTaskResult(ctx context.Context, taskID string, result any) error {
	raw, err := client.GetTaskResultRaw(ctx, taskID)
	if err != nil || result == nil {
		return err
	}
	return json.Unmarshal(raw, result)
}

// CancelTask requests cancellation of a durable task.
func (client *Client) CancelTask(ctx context.Context, taskID string) (mcp.Task, error) {
	var result mcp.Task
	if err := client.Call(ctx, "tasks/cancel", map[string]any{taskIDParam: taskID}, &result); err != nil {
		return mcp.Task{}, err
	}
	return result, nil
}

// ListTasks returns the server's currently retained tasks.
func (client *Client) ListTasks(ctx context.Context) ([]mcp.Task, error) {
	var result struct {
		Tasks []mcp.Task `json:"tasks"`
	}
	if err := client.Call(ctx, "tasks/list", nil, &result); err != nil {
		return nil, err
	}
	return result.Tasks, nil
}

func (client *Client) removePending(id string) {
	client.mu.Lock()
	delete(client.pending, id)
	client.mu.Unlock()
}

func (client *Client) receive(ctx context.Context, payload []byte) error {
	var envelope struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
		Result  json.RawMessage `json:"result"`
		Error   *RPCError       `json:"error"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil || envelope.JSONRPC != rpcVersion {
		return nil //nolint:nilerr // malformed peer messages are ignored safely
	}
	if envelope.Method != "" {
		client.mu.RLock()
		messageCtx := client.ctx //nolint:contextcheck // use the connection lifecycle context for event callbacks
		client.mu.RUnlock()
		if messageCtx == nil {
			messageCtx = ctx
		}
		if len(envelope.ID) == 0 {
			client.enqueueInbound(inboundMessage{ctx: messageCtx, method: envelope.Method, params: append([]byte(nil), envelope.Params...)})
			return nil
		}
		message := inboundMessage{ctx: messageCtx, id: append([]byte(nil), envelope.ID...), method: envelope.Method, params: append([]byte(nil), envelope.Params...), isRequest: true}
		if !client.enqueueInbound(message) && message.ctx.Err() == nil {
			client.dispatchRequest(message.ctx, message.id, message.method, message.params, errors.New("mcp/client: handler capacity reached"))
		}
		return nil
	}
	key := string(envelope.ID)
	var stringID string
	if json.Unmarshal(envelope.ID, &stringID) == nil {
		key = stringID
	}
	client.mu.Lock()
	call := client.pending[key]
	if call != nil {
		delete(client.pending, key)
	}
	client.mu.Unlock()
	if call != nil {
		if envelope.Error != nil {
			call.ch <- rpcResult{err: envelope.Error}
		} else {
			call.ch <- rpcResult{payload: append([]byte(nil), envelope.Result...)}
		}
	}
	return nil
}

func (client *Client) enqueueInbound(message inboundMessage) bool {
	select {
	case <-message.ctx.Done():
		return false
	case client.inbound <- message:
		return true
	default:
		return false
	}
}

func (client *Client) handleInbound(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case message := <-client.inbound:
			if ctx.Err() != nil {
				return
			}
			if message.isRequest {
				client.dispatchRequest(message.ctx, message.id, message.method, message.params, nil) //nolint:contextcheck // preserve the connection lifecycle context from receive
				continue
			}
			client.dispatchNotification(message.ctx, message.method, message.params) //nolint:contextcheck // preserve the connection lifecycle context from receive
		}
	}
}

func (client *Client) dispatchNotification(ctx context.Context, method string, params json.RawMessage) {
	client.mu.RLock()
	handler := client.notifies[method]
	client.mu.RUnlock()
	if handler != nil {
		defer func() { _ = recover() }()
		_ = handler(ctx, params)
	}
}

func (client *Client) dispatchRequest(ctx context.Context, id json.RawMessage, method string, params json.RawMessage, initialErr error) {
	client.mu.RLock()
	handler := client.requests[method]
	client.mu.RUnlock()
	var (
		result any
		err    error
	)
	switch {
	case initialErr != nil:
		err = initialErr
	case handler == nil:
		err = fmt.Errorf("mcp/client: method %s is not supported", method)
	default:
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					err = fmt.Errorf("mcp/client: request handler panic: %v", recovered)
				}
			}()
			result, err = handler(ctx, params)
		}()
	}
	response := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
		Error   *RPCError       `json:"error,omitempty"`
	}{JSONRPC: rpcVersion, ID: id, Result: result}
	if err != nil {
		response.Result = nil
		response.Error = &RPCError{Code: -32603, Message: err.Error()}
	}
	payload, marshalErr := json.Marshal(response)
	if marshalErr == nil {
		_, _ = client.transport.Send(ctx, payload)
	}
}

// Wait blocks until the client's transport closes or ctx is cancelled.
func (client *Client) Wait(ctx context.Context) error { //nolint:contextcheck // waiting follows the caller's context
	if client == nil {
		return ErrClosed
	}
	if err := client.ready(); err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	client.mu.RLock()
	done := client.done
	client.mu.RUnlock()
	select {
	case <-done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}
