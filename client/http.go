/*
 *  Copyright (c) 2026 Mikhail Knyazhev <markus621@yandex.com>. All rights reserved.
 *  Use of this source code is governed by a BSD 3-Clause license that can be found in the LICENSE file.
 */

package client

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	stdhttp "net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxSafeInteger                = 9007199254740991
	defaultMaxResponseBytes int64 = 1 << 20
	defaultReconnectDelay         = 100 * time.Millisecond
	maxErrorBodyBytes             = 4096
	eventScannerBuffer            = 4096
)

var errFinalSSEResponseReceived = errors.New("mcp/client: final SSE response received")

type transportRequestMetadata struct {
	version string
	method  string
	name    string
}

type httpStatusError struct {
	code   int
	status string
	body   string
}

func (err *httpStatusError) Error() string {
	if err == nil {
		return ""
	}
	return fmt.Sprintf("mcp/client: http status %s: %s", err.status, err.body)
}

// HTTPConfig configures the Streamable HTTP client transport.
type HTTPConfig struct {
	Client           *stdhttp.Client
	Headers          stdhttp.Header
	MaxResponseBytes int64
	ReconnectDelay   time.Duration
}

// HTTPTransport implements modern stateless Streamable HTTP and the legacy
// session-bound GET event stream used by older servers.
type HTTPTransport struct {
	endpoint string
	config   HTTPConfig

	mu             sync.Mutex
	started        bool
	closed         bool
	cancel         context.CancelFunc
	ctx            context.Context
	receiver       Receiver
	sessionID      string
	lastEventID    string
	toolHeaders    map[string][]toolParamHeader
	toolCacheReady bool
	eventsStarted  bool
	closeOnce      sync.Once
	ready          chan struct{}
	readyOnce      sync.Once
	eventsErr      chan error
	eventsErrOnce  sync.Once
}

// NewHTTPTransport creates a client for a Streamable HTTP MCP endpoint.
func NewHTTPTransport(endpoint string, config HTTPConfig) (*HTTPTransport, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, errors.New("mcp/client: endpoint must be an http or https URL")
	}
	if parsed.Fragment != "" {
		return nil, errors.New("mcp/client: endpoint must not contain a fragment")
	}
	if config.Client == nil {
		config.Client = stdhttp.DefaultClient
	}
	if config.MaxResponseBytes <= 0 {
		config.MaxResponseBytes = defaultMaxResponseBytes
	}
	if config.ReconnectDelay <= 0 {
		config.ReconnectDelay = defaultReconnectDelay
	}
	config.Headers = config.Headers.Clone()
	return &HTTPTransport{endpoint: parsed.String(), config: config, ready: make(chan struct{}), eventsErr: make(chan error, 1), toolHeaders: map[string][]toolParamHeader{}}, nil
}

// Ready returns a channel closed when Start has registered its receiver.
func (transport *HTTPTransport) Ready() <-chan struct{} { return transport.ready }

// Start registers the receiver and waits until the parent context is done.
// Legacy event streams open after initialize supplies a session; modern
// requests carry their notifications on their own response streams.
func (transport *HTTPTransport) Start(ctx context.Context, receiver Receiver) error { //nolint:contextcheck // transport lifetime is owned by caller context
	if transport == nil {
		return ErrClosed
	}
	if receiver == nil {
		return errors.New("mcp/client: nil http receiver")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	transport.mu.Lock()
	if transport.closed {
		transport.readyOnce.Do(func() { close(transport.ready) })
		transport.mu.Unlock()
		return ErrClosed
	}
	if transport.started {
		transport.mu.Unlock()
		return ErrStarted
	}
	transport.started = true
	transport.ctx, transport.cancel = context.WithCancel(ctx)
	transport.receiver = receiver
	transport.readyOnce.Do(func() { close(transport.ready) })
	transport.mu.Unlock()
	select {
	case <-transport.ctx.Done():
		return transport.ctx.Err()
	case err := <-transport.eventsErr:
		return err
	}
}

// Send posts one JSON-RPC message. A non-empty response body is returned for
// request/response POSTs; asynchronous events are delivered through Receiver.
func (transport *HTTPTransport) Send(ctx context.Context, payload []byte) ([]byte, error) { //nolint:contextcheck,gocyclo,nestif,revive // request context is caller-owned; HTTP response forms are handled here
	if transport == nil {
		return nil, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	transport.mu.Lock()
	if transport.closed {
		transport.mu.Unlock()
		return nil, ErrClosed
	}
	if !transport.started {
		transport.mu.Unlock()
		return nil, ErrNotStarted
	}
	sessionID := transport.sessionID
	transportCtx := transport.ctx
	transport.mu.Unlock()
	sendCtx, cancel := context.WithCancel(ctx)
	stopTransportCancel := context.AfterFunc(transportCtx, cancel)
	defer func() {
		stopTransportCancel()
		cancel()
	}()
	req, err := stdhttp.NewRequestWithContext(sendCtx, stdhttp.MethodPost, transport.endpoint, bytes.NewReader(payload)) //nolint:gosec // endpoint is validated by the constructor
	if err != nil {
		return nil, err
	}
	transport.applyHeaders(req)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	metadata := requestTransportMetadata(payload)
	if metadata.version != "" {
		req.Header.Set("MCP-Protocol-Version", metadata.version)
	}
	//nolint:nestif // modern routing headers and legacy session headers are mutually exclusive
	if metadata.version == modernVersion {
		req.Header.Set("Mcp-Method", metadata.method)
		if metadata.name != "" {
			req.Header.Set("Mcp-Name", encodeHeaderValue(metadata.name))
		}
		if metadata.method == "tools/call" {
			if err := transport.addToolParameterHeaders(req, payload, metadata.name); err != nil {
				return nil, err
			}
		}
	} else if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
		if metadata.version == "" {
			req.Header.Set("MCP-Protocol-Version", "2025-11-25")
		}
	}
	resp, err := transport.config.Client.Do(req) //nolint:bodyclose,gosec // the SSE branch transfers body ownership to readResponseEvents
	if err != nil {
		return nil, err
	}
	mediaType, _, mediaTypeErr := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if mediaTypeErr == nil && mediaType == "text/event-stream" {
		requestID := responseID(payload)
		err := transport.readResponseEvents(sendCtx, resp.Body, requestID)
		if errors.Is(err, errFinalSSEResponseReceived) {
			return nil, nil
		}
		if err == nil {
			return nil, errors.New("mcp/client: SSE response ended before the final JSON-RPC response")
		}
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, responseLimit(transport.config.MaxResponseBytes)))
	if readErr != nil {
		return nil, readErr
	}
	if int64(len(body)) > transport.config.MaxResponseBytes {
		return nil, fmt.Errorf("mcp/client: http response exceeds %d bytes", transport.config.MaxResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var envelope struct {
			JSONRPC string `json:"jsonrpc"`
		}
		if json.Unmarshal(body, &envelope) == nil && envelope.JSONRPC == rpcVersion {
			return body, nil
		}
		return nil, &httpStatusError{code: resp.StatusCode, status: resp.Status, body: strings.TrimSpace(string(body))}
	}
	//nolint:nestif // notification and request responses have different content requirements
	if metadata.version == modernVersion {
		if len(responseID(payload)) == 0 {
			if resp.StatusCode != stdhttp.StatusAccepted || len(body) != 0 {
				return nil, errors.New("mcp/client: accepted modern HTTP notifications must return 202 with an empty body")
			}
			return body, nil
		}
		if mediaTypeErr != nil || mediaType != "application/json" || resp.StatusCode != stdhttp.StatusOK {
			return nil, errors.New("mcp/client: modern HTTP requests require a 200 JSON or SSE response")
		}
	}
	if sessionID == "" {
		if discovered := resp.Header.Get("Mcp-Session-Id"); discovered != "" {
			transport.mu.Lock()
			if transport.sessionID == "" {
				transport.sessionID = discovered
			}
			transport.mu.Unlock()
			transport.startEvents()
		}
	}
	return body, nil
}

func responseID(payload []byte) json.RawMessage {
	var envelope struct {
		ID json.RawMessage `json:"id"`
	}
	if json.Unmarshal(payload, &envelope) != nil {
		return nil
	}
	return envelope.ID
}

func requestTransportMetadata(payload []byte) transportRequestMetadata {
	var request struct {
		Method string `json:"method"`
		Params struct {
			Name string                     `json:"name"`
			URI  string                     `json:"uri"`
			Meta map[string]json.RawMessage `json:"_meta"`
		} `json:"params"`
	}
	if json.Unmarshal(payload, &request) != nil {
		return transportRequestMetadata{}
	}
	version, method, name := "", request.Method, request.Params.Name
	if method == "resources/read" {
		name = request.Params.URI
	}
	_ = json.Unmarshal(request.Params.Meta["io.modelcontextprotocol/protocolVersion"], &version)
	return transportRequestMetadata{version: version, method: method, name: name}
}

func encodeHeaderValue(value string) string {
	unsafe := strings.TrimSpace(value) != value || strings.HasPrefix(value, "=?base64?") && strings.HasSuffix(value, "?=")
	for _, char := range []byte(value) {
		if char < 0x20 || char > 0x7e {
			unsafe = true
			break
		}
	}
	if !unsafe {
		return value
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(value)) + "?="
}

type toolParamHeader struct {
	name string
	path []string
	kind string
}

func (transport *HTTPTransport) cacheToolDefinitions(tools []Tool) []Tool {
	cache := make(map[string][]toolParamHeader, len(tools))
	filtered := make([]Tool, 0, len(tools))
	for _, tool := range tools {
		headers, err := collectToolParameterHeaders(tool.InputSchema)
		if err != nil {
			continue
		}
		filtered = append(filtered, tool)
		if len(headers) > 0 {
			cache[tool.Name] = headers
		}
	}
	transport.mu.Lock()
	transport.toolHeaders = cache
	transport.toolCacheReady = true
	transport.mu.Unlock()
	return filtered
}

func (transport *HTTPTransport) hasToolDefinitions() bool {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	return transport.toolCacheReady
}

func collectToolParameterHeaders(schema map[string]any) ([]toolParamHeader, error) {
	if schema == nil {
		return nil, nil
	}
	if schema["type"] != "object" {
		return nil, errors.New("tool inputSchema must be an object schema")
	}
	collector := toolHeaderCollector{seen: map[string]struct{}{}}
	if err := collector.walk(schema, nil, true); err != nil {
		return nil, err
	}
	return collector.headers, nil
}

type toolHeaderCollector struct {
	seen    map[string]struct{}
	headers []toolParamHeader
}

func (collector *toolHeaderCollector) walk(value any, path []string, reachable bool) error {
	object, ok := value.(map[string]any)
	if !ok {
		return collector.walkList(value, path)
	}
	if err := collector.add(object, path, reachable); err != nil {
		return err
	}
	return collector.walkChildren(object, path, reachable)
}

func (collector *toolHeaderCollector) add(object map[string]any, path []string, reachable bool) error {
	rawName, exists := object["x-mcp-header"]
	if !exists {
		return nil
	}
	name, nameOK := rawName.(string)
	kind, typeOK := object["type"].(string)
	if !reachable || len(path) == 0 || !nameOK || !validHeaderToken(name) || !typeOK || kind != "string" && kind != "integer" && kind != "boolean" {
		return errors.New("invalid x-mcp-header annotation")
	}
	key := strings.ToLower(name)
	if _, duplicate := collector.seen[key]; duplicate {
		return errors.New("duplicate x-mcp-header annotation")
	}
	collector.seen[key] = struct{}{}
	collector.headers = append(collector.headers, toolParamHeader{name: name, path: append([]string(nil), path...), kind: kind})
	return nil
}

func (collector *toolHeaderCollector) walkChildren(object map[string]any, path []string, reachable bool) error {
	for key, child := range object {
		if key == "properties" {
			if err := collector.walkProperties(child, path, reachable); err != nil {
				return err
			}
			continue
		}
		if err := collector.walkList(child, path); err != nil {
			return err
		}
	}
	return nil
}

func (collector *toolHeaderCollector) walkProperties(value any, path []string, reachable bool) error {
	properties, ok := value.(map[string]any)
	if !ok {
		return errors.New("invalid properties schema")
	}
	for property, schema := range properties {
		childPath := append(append([]string(nil), path...), property)
		if err := collector.walk(schema, childPath, reachable); err != nil {
			return err
		}
	}
	return nil
}

func (collector *toolHeaderCollector) walkList(value any, path []string) error {
	if object, ok := value.(map[string]any); ok {
		return collector.walk(object, path, false)
	}
	values, ok := value.([]any)
	if !ok {
		return nil
	}
	for _, child := range values {
		if err := collector.walk(child, path, false); err != nil {
			return err
		}
	}
	return nil
}

func validHeaderToken(value string) bool {
	if value == "" {
		return false
	}
	for _, char := range []byte(value) {
		if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", rune(char)) {
			continue
		}
		return false
	}
	return true
}

func (transport *HTTPTransport) addToolParameterHeaders(request *stdhttp.Request, payload []byte, name string) error {
	transport.mu.Lock()
	headers := append([]toolParamHeader(nil), transport.toolHeaders[name]...)
	transport.mu.Unlock()
	if len(headers) == 0 {
		return nil
	}
	var message struct {
		Params struct {
			Arguments json.RawMessage `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal(payload, &message); err != nil {
		return err
	}
	arguments := map[string]any{}
	if len(message.Params.Arguments) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(message.Params.Arguments))
		decoder.UseNumber()
		if err := decoder.Decode(&arguments); err != nil {
			return fmt.Errorf("mcp/client: invalid tool arguments for HTTP headers: %w", err)
		}
	}
	for _, header := range headers {
		var value any = arguments
		for _, key := range header.path {
			object, ok := value.(map[string]any)
			if !ok {
				value = nil
				break
			}
			value = object[key]
		}
		if value == nil {
			continue
		}
		text, err := headerValue(value, header.kind)
		if err != nil {
			return fmt.Errorf("mcp/client: tool argument %s: %w", strings.Join(header.path, "."), err)
		}
		request.Header.Set("Mcp-Param-"+header.name, encodeHeaderValue(text))
	}
	return nil
}

func headerValue(value any, kind string) (string, error) {
	switch kind {
	case "string":
		text, ok := value.(string)
		if !ok {
			return "", errors.New("must be a string")
		}
		return text, nil
	case "boolean":
		boolean, ok := value.(bool)
		if !ok {
			return "", errors.New("must be a boolean")
		}
		return strconv.FormatBool(boolean), nil
	case "integer":
		var integer int64
		switch number := value.(type) {
		case json.Number:
			parsed, err := number.Int64()
			if err != nil {
				floatValue, floatErr := number.Float64()
				if floatErr != nil || math.Trunc(floatValue) != floatValue || math.Abs(floatValue) > 9007199254740991 {
					return "", errors.New("must be a safe integer")
				}
				integer = int64(floatValue)
			} else {
				integer = parsed
			}
		case float64:
			if math.Trunc(number) != number || math.Abs(number) > 9007199254740991 {
				return "", errors.New("must be a safe integer")
			}
			integer = int64(number)
		default:
			return "", errors.New("must be an integer")
		}
		if math.Abs(float64(integer)) > maxSafeInteger {
			return "", errors.New("must be a safe integer")
		}
		return strconv.FormatInt(integer, 10), nil
	default:
		return "", errors.New("unsupported header parameter type")
	}
}

func (transport *HTTPTransport) readResponseEvents(ctx context.Context, body io.ReadCloser, requestID json.RawMessage) error {
	defer func() { _ = body.Close() }()
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, eventScannerBuffer), scannerLimit(transport.config.MaxResponseBytes))
	var data strings.Builder
	flush := func() error {
		if data.Len() == 0 {
			return nil
		}
		payload := []byte(data.String())
		data.Reset()
		transport.mu.Lock()
		receiver := transport.receiver
		transport.mu.Unlock()
		if receiver == nil {
			return nil
		}
		if err := receiver(ctx, payload); err != nil {
			return err
		}
		if sameResponseID(payload, requestID) {
			return errFinalSSEResponseReceived
		}
		return nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			if err := flush(); err != nil {
				return err
			}
		case strings.HasPrefix(line, "data:"):
			value := strings.TrimPrefix(line, "data:")
			value = strings.TrimPrefix(value, " ")
			if data.Len() > 0 {
				_ = data.WriteByte('\n')
			}
			_, _ = data.WriteString(value)
		}
	}
	if err := flush(); err != nil {
		return err
	}
	return scanner.Err()
}

func sameResponseID(payload []byte, requestID json.RawMessage) bool {
	if len(requestID) == 0 {
		return false
	}
	var envelope struct {
		ID json.RawMessage `json:"id"`
	}
	return json.Unmarshal(payload, &envelope) == nil && bytes.Equal(envelope.ID, requestID)
}

func (transport *HTTPTransport) applyHeaders(req *stdhttp.Request) {
	for key, values := range transport.config.Headers {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
}

func (transport *HTTPTransport) startEvents() {
	transport.mu.Lock()
	if transport.eventsStarted || transport.ctx == nil || transport.sessionID == "" {
		transport.mu.Unlock()
		return
	}
	transport.eventsStarted = true
	ctx := transport.ctx
	transport.mu.Unlock()
	go transport.eventsLoop(ctx)
}

func (transport *HTTPTransport) eventsLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		if err := transport.readEvents(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			var permanent eventStreamError
			if errors.As(err, &permanent) {
				transport.eventsErrOnce.Do(func() { transport.eventsErr <- err })
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(transport.config.ReconnectDelay):
			}
		}
	}
}

func (transport *HTTPTransport) readEvents(ctx context.Context) error {
	transport.mu.Lock()
	sessionID, lastID := transport.sessionID, transport.lastEventID
	transport.mu.Unlock()
	req, err := stdhttp.NewRequestWithContext(ctx, stdhttp.MethodGet, transport.endpoint, nil)
	if err != nil {
		return err
	}
	transport.applyHeaders(req)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Mcp-Session-Id", sessionID)
	req.Header.Set("MCP-Protocol-Version", "2025-11-25")
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := transport.config.Client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != stdhttp.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return eventStreamError{message: fmt.Sprintf("mcp/client: event stream status %s: %s", resp.Status, strings.TrimSpace(string(body)))}
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, eventScannerBuffer), scannerLimit(transport.config.MaxResponseBytes))
	var data strings.Builder
	var eventID string
	flush := func() error {
		if data.Len() == 0 {
			return nil
		}
		transport.mu.Lock()
		transport.lastEventID = eventID
		receiver := transport.receiver
		transport.mu.Unlock()
		payload := []byte(data.String())
		data.Reset()
		if receiver == nil {
			return nil
		}
		return receiver(ctx, payload)
	}
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			if err := flush(); err != nil {
				return err
			}
		case strings.HasPrefix(line, "data:"):
			value := strings.TrimPrefix(line, "data:")
			value = strings.TrimPrefix(value, " ")
			if data.Len() > 0 {
				_ = data.WriteByte('\n')
			}
			_, _ = data.WriteString(value)
		case strings.HasPrefix(line, "id:"):
			eventID = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		}
	}
	if err := flush(); err != nil {
		return err
	}
	if err := scanner.Err(); err != nil {
		return eventStreamError{message: fmt.Sprintf("mcp/client: read event stream: %v", err)}
	}
	return ErrTransportClosed
}

type eventStreamError struct{ message string }

func (err eventStreamError) Error() string { return err.message }

// Close cancels the event stream and future sends.
func (transport *HTTPTransport) Close() error {
	if transport == nil {
		return nil
	}
	transport.closeOnce.Do(func() {
		transport.mu.Lock()
		transport.closed = true
		if transport.cancel != nil {
			transport.cancel()
		}
		transport.mu.Unlock()
		transport.readyOnce.Do(func() { close(transport.ready) })
	})
	return nil
}
