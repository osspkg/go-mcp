/*
 *  Copyright (c) 2026 Mikhail Knyazhev <markus621@yandex.com>. All rights reserved.
 *  Use of this source code is governed by a BSD 3-Clause license that can be found in the LICENSE file.
 */

package mcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	mimeTypeField               = "mimeType"
	uriField                    = "uri"
	jsonRPCErrorParse           = -32700
	jsonRPCErrorInvalidRequest  = -32600
	jsonRPCErrorInvalidParams   = -32602
	legacyErrorResourceNotFound = -32002
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type toolResultError struct{ result any }

func (err toolResultError) Error() string { return "tool execution returned an error result" }

type protocolError struct {
	code    int
	message string
}

func (err protocolError) Error() string { return err.message }

var (
	errClientCancelled = errors.New("mcp: request cancelled by client")
	errNoResponse      = errors.New("mcp: request was cancelled and has no response")
)

// ServeJSON processes one JSON-RPC request. A nil response represents a JSON-RPC notification.
func (server *Server) ServeJSON(ctx context.Context, payload []byte, meta RequestMeta) ([]byte, error) { //nolint:gocyclo,nestif,revive // JSON-RPC validation and response mapping must remain ordered
	if ctx == nil {
		ctx = context.Background() //nolint:contextcheck // a nil transport context has no parent
	}
	server.seal()
	var request rpcRequest
	if err := json.Unmarshal(payload, &request); err != nil {
		var syntaxErr *json.SyntaxError
		code, message := jsonRPCErrorInvalidRequest, "invalid request"
		if errors.As(err, &syntaxErr) {
			code, message = jsonRPCErrorParse, "parse error"
		}
		return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{Code: code, Message: message}}) //nolint:goconst // JSON-RPC wire literal
	}
	if request.JSONRPC != "2.0" || request.Method == "" || !validParams(request.Params) {
		return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: -32600, Message: "invalid request"}})
	}
	protocolMeta, modern, metaErr := requestProtocolMeta(request.Params)
	if request.Method == "server/discover" && !modern && metaErr == nil {
		metaErr = protocolError{code: -32602, message: "modern request metadata is required"}
	}
	if metaErr != nil {
		if len(request.ID) == 0 {
			// JSON-RPC notifications never receive a response, even when their
			// method parameters or MCP metadata are invalid.
			return nil, nil
		}
		var protocolErr protocolError
		if errors.As(metaErr, &protocolErr) {
			return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: protocolErr.code, Message: protocolErr.message}})
		}
		var dataErr protocolErrorData
		if errors.As(metaErr, &dataErr) {
			return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: dataErr.code, Message: dataErr.message, Data: dataErr.data}})
		}
		return nil, metaErr
	}
	if !validRequestID(request.ID) || modern && len(request.ID) > 0 && !validModernRequestID(request.ID) {
		return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: -32600, Message: "invalid request"}})
	}
	//nolint:nestif // per-request metadata assignment is grouped by protocol era
	if modern {
		meta.ProtocolVersion = protocolMeta.ProtocolVersion
		meta.ClientInfo = protocolMeta.ClientInfo
		meta.ClientCapabilities = protocolMeta.ClientCapabilities
		meta.LogLevel = protocolMeta.LogLevel
		meta.Modern = true
		meta.Call = nil
	}
	var inputResponses map[string]json.RawMessage
	var requestState string
	//nolint:nestif // modern retries validate optional response and state objects
	if modern {
		var retry struct {
			InputResponses json.RawMessage `json:"inputResponses"`
			RequestState   json.RawMessage `json:"requestState"`
		}
		if err := json.Unmarshal(request.Params, &retry); err != nil {
			return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: -32602, Message: "invalid retry parameters"}})
		}
		if len(retry.InputResponses) > 0 {
			if string(retry.InputResponses) == "null" || json.Unmarshal(retry.InputResponses, &inputResponses) != nil || inputResponses == nil {
				return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: -32602, Message: "inputResponses must be an object"}})
			}
			for _, response := range inputResponses {
				var object map[string]json.RawMessage
				if json.Unmarshal(response, &object) != nil || object == nil {
					return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: -32602, Message: "inputResponses values must be objects"}})
				}
			}
		}
		if len(retry.RequestState) > 0 && (string(retry.RequestState) == "null" || json.Unmarshal(retry.RequestState, &requestState) != nil) {
			return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: -32602, Message: "requestState must be a string"}})
		}
	}
	handler := Handler(server.dispatch)
	server.mu.RLock()
	for index := len(server.middleware) - 1; index >= 0; index-- {
		handler = server.middleware[index](handler)
	}
	server.mu.RUnlock()
	observed := Request{ID: request.ID, Method: request.Method, Params: request.Params, InputResponses: inputResponses, RequestState: requestState, Meta: meta}
	if !modern {
		server.registerPeer(meta.SessionID, meta)
	}
	started := time.Now()
	defer func() { server.observe(ctx, observed, time.Since(started)) }()
	requestCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(context.Canceled)
	requestCtx = context.WithValue(requestCtx, requestContextKey{}, observed)
	if len(request.ID) > 0 {
		key, active := server.trackRequest(meta.SessionID, request.ID, cancel)
		defer server.untrackRequest(key, active)
	}
	result, err := invokeHandler(requestCtx, handler, observed)
	if errors.Is(err, errNoResponse) {
		return nil, nil
	}
	if errors.Is(context.Cause(requestCtx), errClientCancelled) {
		return nil, nil
	}
	if len(request.ID) == 0 {
		return nil, nil
	}
	//nolint:nestif // protocol error, MRTR result, and tool result each have a distinct response shape
	if err != nil {
		var inputErr InputRequiredError
		hasInputErr := errors.As(err, &inputErr)
		if modern && !hasInputErr {
			var elicitationErr URLElicitationRequiredError
			if errors.As(err, &elicitationErr) {
				inputErr, hasInputErr = urlElicitationInputError(elicitationErr)
			}
		}
		if hasInputErr && modern {
			result, validationErr := inputRequiredResult(request.Method, inputErr, meta.ClientCapabilities)
			if validationErr != nil {
				var protocolErr protocolError
				if errors.As(validationErr, &protocolErr) {
					return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: protocolErr.code, Message: protocolErr.message}})
				}
				var dataErr protocolErrorData
				if errors.As(validationErr, &dataErr) {
					return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: dataErr.code, Message: dataErr.message, Data: dataErr.data}})
				}
				return nil, validationErr
			}
			wrappedResult, wrapErr := modernResultWithInput(request.Method, result, server.modernServerInfo(), true)
			if wrapErr != nil {
				return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: -32603, Message: "internal error"}})
			}
			return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Result: wrappedResult})
		}
		var protocolErr protocolError
		if errors.As(err, &protocolErr) {
			return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: protocolErr.code, Message: protocolErr.message}})
		}
		var dataErr protocolErrorData
		if errors.As(err, &dataErr) {
			return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: dataErr.code, Message: dataErr.message, Data: dataErr.data}})
		}
		var toolErr toolResultError
		if errors.As(err, &toolErr) {
			result := toolErr.result
			if modern {
				result, err = modernResult(request.Method, result, server.modernServerInfo())
				if err != nil {
					return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: -32603, Message: "internal error"}})
				}
			}
			return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Result: result})
		}
		var elicitationErr URLElicitationRequiredError
		if errors.As(err, &elicitationErr) {
			if modern {
				return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: -32603, Message: "URL elicitation is not available in modern MCP; use multi-round-trip requests"}})
			}
			return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: -32042, Message: "URL elicitation required", Data: map[string]any{"elicitations": elicitationErr.Elicitations}}})
		}
		if modern {
			return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: modernErrorFor(err)})
		}
		return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: errorFor(err)})
	}
	if modern {
		result, err = modernResult(request.Method, result, server.modernServerInfo())
		if err != nil {
			return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: responseID(request.ID), Error: &rpcError{Code: -32603, Message: "internal error"}})
		}
	}
	return encodeResponse(rpcResponse{JSONRPC: "2.0", ID: request.ID, Result: result})
}

func invokeHandler(ctx context.Context, handler Handler, request Request) (result any, err error) { //nolint:nonamedreturns // panic recovery replaces the returned error
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("mcp: handler panic: %v", recovered)
		}
	}()
	return handler(ctx, request)
}

func (server *Server) observe(ctx context.Context, request Request, duration time.Duration) {
	server.mu.RLock()
	observers := append([]RequestObserver(nil), server.observers...)
	server.mu.RUnlock()
	for _, observer := range observers {
		func() {
			defer func() { _ = recover() }()
			observer(ctx, request, duration)
		}()
	}
}

type activeRequestKey struct {
	sessionID string
	id        string
}

type activeRequest struct{ cancel context.CancelCauseFunc }

func (server *Server) trackRequest(sessionID string, id json.RawMessage, cancel context.CancelCauseFunc) (activeRequestKey, *activeRequest) {
	key := activeRequestKey{sessionID: sessionID, id: string(id)}
	active := &activeRequest{cancel: cancel}
	server.mu.Lock()
	server.active[key] = active
	server.mu.Unlock()
	return key, active
}

func (server *Server) untrackRequest(key activeRequestKey, active *activeRequest) {
	server.mu.Lock()
	if server.active[key] == active {
		delete(server.active, key)
	}
	server.mu.Unlock()
}

func validRequestID(id json.RawMessage) bool {
	return len(id) == 0 || validModernRequestID(id)
}

func validParams(params json.RawMessage) bool {
	if len(params) == 0 {
		return true
	}
	var value any
	if json.Unmarshal(params, &value) != nil {
		return false
	}
	_, ok := value.(map[string]any)
	return ok
}

func encodeResponse(response rpcResponse) ([]byte, error) {
	return json.Marshal(response)
}

func responseID(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}

func errorFor(err error) *rpcError {
	switch {
	case errors.Is(err, ErrUnauthorized):
		return &rpcError{Code: -32001, Message: "unauthorized"}
	case errors.Is(err, ErrForbidden):
		return &rpcError{Code: -32003, Message: "forbidden"}
	default:
		return &rpcError{Code: -32603, Message: "internal error"}
	}
}

func modernErrorFor(err error) *rpcError {
	switch {
	case errors.Is(err, ErrUnauthorized):
		return &rpcError{Code: -32001, Message: "unauthorized"}
	case errors.Is(err, ErrForbidden):
		return &rpcError{Code: -32003, Message: "forbidden"}
	default:
		return &rpcError{Code: -32603, Message: "internal error"}
	}
}

func (server *Server) dispatch(ctx context.Context, request Request) (any, error) {
	if request.Meta.Modern {
		switch request.Method {
		case "initialize", "ping", "logging/setLevel", "tasks/get", "tasks/result", "tasks/cancel", "tasks/list", "resources/subscribe", "resources/unsubscribe", "$/cancelRequest", "notifications/elicitation/complete":
			return nil, protocolError{code: -32601, message: "method not found"}
		}
	}
	switch request.Method {
	case "server/discover":
		return server.discover(), nil
	case "initialize":
		return server.initialize(), nil
	case "subscriptions/listen":
		if !request.Meta.Modern {
			return nil, protocolError{code: -32601, message: "method not found"}
		}
		return server.listen(ctx, request)
	case "ping":
		return map[string]any{}, nil
	case "$/cancelRequest":
		return nil, server.cancelRequest(request)
	case "notifications/cancelled":
		return nil, server.cancelRequest(request)
	case "notifications/elicitation/complete":
		return map[string]any{}, nil
	case "logging/setLevel":
		return server.setLogLevel(request.Params)
	case "tasks/get":
		return server.getTask(ctx, request.Params)
	case "tasks/result":
		return server.getTaskResult(ctx, request.Params)
	case "tasks/cancel":
		return server.cancelTask(ctx, request.Params)
	case "tasks/list":
		return server.listTasks(ctx)
	case "tools/list":
		result := server.listTools()
		if request.Meta.Modern {
			if tools, ok := result["tools"].([]any); ok {
				for _, entry := range tools {
					if value, ok := entry.(map[string]any); ok {
						delete(value, "execution")
					}
				}
			}
		}
		return result, nil
	case "tools/call":
		return server.callTool(ctx, request.Params)
	case "resources/list":
		return server.listResources(), nil
	case "resources/templates/list":
		return server.listTemplates(), nil
	case "resources/read":
		return server.readResource(ctx, request.Params)
	case "resources/subscribe":
		return server.subscribeResource(request)
	case "resources/unsubscribe":
		return server.unsubscribeResource(request)
	case "prompts/list":
		return server.listPrompts(), nil
	case "prompts/get":
		return server.getPrompt(ctx, request.Params)
	default:
		return nil, protocolError{code: -32601, message: "method not found"}
	}
}

func (server *Server) setLogLevel(params json.RawMessage) (any, error) {
	var input struct {
		Level LogLevel `json:"level"`
	}
	if err := json.Unmarshal(params, &input); err != nil || !validLogLevel(input.Level) {
		return nil, protocolError{code: -32602, message: "invalid logging level"}
	}
	server.mu.Lock()
	server.logLevel = input.Level
	server.mu.Unlock()
	return map[string]any{}, nil
}

func (server *Server) subscribeResource(request Request) (any, error) {
	var input struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(request.Params, &input); err != nil || input.URI == "" {
		return nil, protocolError{code: -32602, message: "invalid resource subscription"}
	}
	server.subscribe(request.Meta.SessionID, input.URI)
	return map[string]any{}, nil
}

func (server *Server) unsubscribeResource(request Request) (any, error) {
	var input struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(request.Params, &input); err != nil || input.URI == "" {
		return nil, protocolError{code: -32602, message: "invalid resource subscription"}
	}
	server.unsubscribe(request.Meta.SessionID, input.URI)
	return map[string]any{}, nil
}

func (server *Server) cancelRequest(request Request) error {
	var input struct {
		ID json.RawMessage `json:"requestId"`
	}
	if err := json.Unmarshal(request.Params, &input); err != nil || !validRequestID(input.ID) || len(input.ID) == 0 {
		return protocolError{code: -32602, message: "invalid cancellation parameters"}
	}
	server.mu.RLock()
	active := server.active[activeRequestKey{sessionID: request.Meta.SessionID, id: string(input.ID)}]
	server.mu.RUnlock()
	if active != nil {
		active.cancel(errClientCancelled)
	}
	return nil
}

func (server *Server) initialize() map[string]any {
	capabilities := mapsClone(server.capabilities)
	if capabilities == nil {
		capabilities = map[string]any{}
	}
	server.mu.RLock()
	hasTools := len(server.tools) > 0
	hasResources := len(server.resources) > 0 || len(server.templates) > 0
	hasPrompts := len(server.prompts) > 0
	server.mu.RUnlock()
	if hasTools {
		if _, exists := capabilities["tools"]; !exists {
			capabilities["tools"] = map[string]any{"listChanged": true} //nolint:goconst // capability field name
		}
	}
	if hasResources {
		if _, exists := capabilities["resources"]; !exists {
			capabilities["resources"] = map[string]any{"listChanged": true, "subscribe": true}
		}
	}
	if hasPrompts {
		if _, exists := capabilities["prompts"]; !exists {
			capabilities["prompts"] = map[string]any{"listChanged": true}
		}
	}
	if _, exists := capabilities["logging"]; !exists {
		capabilities["logging"] = map[string]any{}
	}
	if _, exists := capabilities["tasks"]; !exists {
		capabilities["tasks"] = map[string]any{"cancel": map[string]any{}, "list": map[string]any{}, "requests": map[string]any{"tools": map[string]any{"call": map[string]any{}}}}
	}
	serverInfo := map[string]any{"name": server.info.Name, "version": server.info.Version} //nolint:goconst // protocol field names
	result := map[string]any{
		"protocolVersion": "2025-11-25",
		"capabilities":    capabilities,
		"serverInfo":      serverInfo,
	}
	if server.info.Instructions != "" {
		result["instructions"] = server.info.Instructions
	}
	if server.info.Description != "" {
		serverInfo["description"] = server.info.Description
	}
	if server.info.Title != "" {
		serverInfo["title"] = server.info.Title
	}
	if server.info.WebsiteURL != "" {
		serverInfo["websiteUrl"] = server.info.WebsiteURL
	}
	if len(server.info.Icons) > 0 {
		serverInfo["icons"] = server.info.Icons
	}
	return result
}

func (server *Server) listTools() map[string]any {
	server.mu.RLock()
	defer server.mu.RUnlock()
	items := make([]any, 0, len(server.tools))
	for _, name := range sortedKeys(server.tools) {
		item := server.tools[name]
		entry := map[string]any{"name": item.name, "description": item.description, "inputSchema": item.inputSchema} //nolint:goconst // protocol field names
		if item.title != "" {
			entry["title"] = item.title
		}
		if item.outputSchema != nil {
			entry["outputSchema"] = item.outputSchema
		}
		if item.annotations != nil {
			entry["annotations"] = item.annotations
		}
		if len(item.icons) > 0 {
			entry["icons"] = item.icons
		}
		if item.taskSupport != "" {
			entry["execution"] = map[string]any{"taskSupport": item.taskSupport}
		}
		items = append(items, entry)
	}
	return map[string]any{"tools": items}
}

func toolErrorResult() map[string]any {
	return map[string]any{
		"content": []any{map[string]any{"type": "text", "text": "tool execution failed"}}, //nolint:goconst // protocol field name
		"isError": true,
	}
}

func (server *Server) callTool(ctx context.Context, params json.RawMessage) (any, error) { //nolint:nestif // task and MRTR errors map to distinct protocol results
	var input struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Task      *TaskMetadata   `json:"task,omitempty"`
	}
	if err := json.Unmarshal(params, &input); err != nil || input.Name == "" {
		return nil, protocolError{code: -32602, message: "invalid tool parameters"}
	}
	server.mu.RLock()
	item, ok := server.tools[input.Name]
	server.mu.RUnlock()
	if !ok {
		return nil, protocolError{code: -32602, message: "unknown tool"}
	}
	if len(input.Arguments) == 0 {
		input.Arguments = json.RawMessage("{}")
	}
	if request, ok := RequestFromContext(ctx); ok && request.Meta.Modern && request.Meta.Transport == "http" {
		if err := validateToolParameterHeaders(item.inputSchema, input.Arguments, request.Meta.ParameterHeaders); err != nil {
			return nil, err
		}
	}
	//nolint:nestif // task errors must be converted to the legacy task contract
	if input.Task != nil {
		if request, ok := RequestFromContext(ctx); ok && request.Meta.Modern {
			return nil, protocolError{code: -32602, message: "task execution extension is not enabled"}
		}
		if input.Task.TTL < 0 || input.Task.TTL > maxTaskTTLMillis {
			return nil, protocolError{code: -32602, message: "invalid task TTL"}
		}
		ttl := time.Duration(input.Task.TTL) * time.Millisecond
		task, err := server.startTask(ctx, ttl, func(taskCtx context.Context) (any, error) {
			result, callErr := item.call(taskCtx, input.Arguments)
			if callErr != nil {
				var required InputRequiredError
				if errors.As(callErr, &required) {
					return nil, callErr
				}
				return toolErrorResult(), nil //nolint:nilerr // tool errors are protocol results
			}
			return result, nil
		}, true)
		if err != nil {
			return nil, err
		}
		return map[string]any{"task": task}, nil
	}
	result, err := item.call(ctx, input.Arguments)
	if err != nil {
		var required InputRequiredError
		if errors.As(err, &required) {
			return nil, err
		}
		return nil, toolResultError{result: toolErrorResult()}
	}
	return result, nil
}

func validateToolParameterHeaders(schema map[string]any, arguments json.RawMessage, headers map[string][]string) error {
	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(string(arguments)))
	decoder.UseNumber()
	var values map[string]any
	if err := decoder.Decode(&values); err != nil || values == nil {
		return protocolError{code: -32602, message: "tool arguments must be an object"}
	}
	return validateToolParameterProperties(properties, values, headers)
}

func validateToolParameterProperties(properties, values map[string]any, headers map[string][]string) error {
	for name, rawSchema := range properties {
		property, ok := rawSchema.(map[string]any)
		if !ok {
			continue
		}
		value := values[name]
		if rawHeader, exists := property["x-mcp-header"]; exists {
			headerName, ok := rawHeader.(string)
			if !ok || !matchesToolParameterHeader(value, property, headers[strings.ToLower(headerName)]) {
				return protocolError{code: -32020, message: "tool parameter headers do not match request arguments"}
			}
		}
		if nested, ok := property["properties"].(map[string]any); ok && value != nil {
			object, ok := value.(map[string]any)
			if !ok {
				continue
			}
			if err := validateToolParameterProperties(nested, object, headers); err != nil {
				return err
			}
		}
	}
	return nil
}

func matchesToolParameterHeader(value any, property map[string]any, values []string) bool {
	if value == nil {
		return len(values) == 0
	}
	if len(values) != 1 {
		return false
	}
	decoded, ok := decodeToolParameterHeader(values[0])
	if !ok {
		return false
	}
	switch property["type"] {
	case "string":
		text, ok := value.(string)
		return ok && decoded == text
	case "boolean":
		boolean, ok := value.(bool)
		return ok && decoded == strconv.FormatBool(boolean)
	case "integer":
		number, ok := value.(json.Number)
		if !ok {
			return false
		}
		bodyNumber, err := number.Float64()
		if err != nil || math.IsInf(bodyNumber, 0) || math.IsNaN(bodyNumber) || math.Trunc(bodyNumber) != bodyNumber || math.Abs(bodyNumber) > 9007199254740991 {
			return false
		}
		headerNumber, err := strconv.ParseFloat(decoded, 64)
		return err == nil && !math.IsInf(headerNumber, 0) && !math.IsNaN(headerNumber) && math.Trunc(headerNumber) == headerNumber && math.Abs(headerNumber) <= 9007199254740991 && headerNumber == bodyNumber
	default:
		return false
	}
}

func decodeToolParameterHeader(value string) (string, bool) {
	for _, char := range []byte(value) {
		if char != '\t' && (char < 0x20 || char > 0x7e) {
			return "", false
		}
	}
	const prefix, suffix = "=?base64?", "?="
	hasPrefix := strings.HasPrefix(value, prefix)
	hasSuffix := strings.HasSuffix(value, suffix)
	if hasPrefix && hasSuffix {
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(strings.TrimPrefix(value, prefix), suffix))
		if err != nil || !utf8.Valid(decoded) {
			return "", false
		}
		return string(decoded), true
	}
	if strings.Trim(value, " \t") != value {
		return "", false
	}
	return value, true
}

func (server *Server) getTask(ctx context.Context, params json.RawMessage) (any, error) {
	var input struct {
		TaskID string `json:"taskId"`
	}
	if err := json.Unmarshal(params, &input); err != nil || input.TaskID == "" {
		return nil, protocolError{code: -32602, message: "invalid task parameters"} //nolint:goconst // shared protocol error
	}
	task, err := server.taskForOwner(taskOwner(ctx), input.TaskID)
	if err != nil {
		return nil, protocolError{code: -32004, message: "task not found"} //nolint:goconst // shared protocol error
	}
	return task, nil
}

func (server *Server) getTaskResult(ctx context.Context, params json.RawMessage) (any, error) {
	var input struct {
		TaskID string `json:"taskId"`
	}
	if err := json.Unmarshal(params, &input); err != nil || input.TaskID == "" {
		return nil, protocolError{code: -32602, message: "invalid task parameters"}
	}
	result, err := server.taskResultForOwner(taskOwner(ctx), input.TaskID)
	if err != nil {
		if errors.Is(err, ErrTaskNotReady) {
			return nil, protocolError{code: -32005, message: "task result is not ready"}
		}
		if errors.Is(err, ErrTaskNotFound) {
			return nil, protocolError{code: -32004, message: "task not found"}
		}
		return nil, err
	}
	return result, nil
}

func (server *Server) cancelTask(ctx context.Context, params json.RawMessage) (any, error) {
	var input struct {
		TaskID string `json:"taskId"`
	}
	if err := json.Unmarshal(params, &input); err != nil || input.TaskID == "" {
		return nil, protocolError{code: -32602, message: "invalid task parameters"}
	}
	task, err := server.cancelTaskForOwner(taskOwner(ctx), input.TaskID)
	if err != nil {
		return nil, protocolError{code: -32004, message: "task not found"}
	}
	return task, nil
}

func (server *Server) listTasks(ctx context.Context) (any, error) {
	server.mu.Lock()
	server.cleanupTasksLocked(time.Now())
	items := make([]Task, 0, len(server.tasks))
	for _, record := range server.tasks {
		if record.owner == taskOwner(ctx) {
			items = append(items, record.snapshot())
		}
	}
	server.mu.Unlock()
	sort.Slice(items, func(left, right int) bool { return items[left].TaskID < items[right].TaskID })
	return map[string]any{"tasks": items}, nil
}

func (server *Server) listResources() map[string]any {
	server.mu.RLock()
	defer server.mu.RUnlock()
	items := make([]any, 0, len(server.resources))
	for _, uri := range sortedKeys(server.resources) {
		item := server.resources[uri]
		entry := map[string]any{uriField: item.URI, "name": item.Name, "description": item.Description, mimeTypeField: item.MIMEType}
		if item.Title != "" {
			entry["title"] = item.Title
		}
		if item.Annotations != nil {
			entry["annotations"] = item.Annotations
		}
		if len(item.Icons) > 0 {
			entry["icons"] = item.Icons
		}
		items = append(items, entry)
	}
	return map[string]any{"resources": items}
}

func (server *Server) listTemplates() map[string]any {
	server.mu.RLock()
	defer server.mu.RUnlock()
	items := make([]any, 0, len(server.templates))
	for _, item := range server.templates {
		entry := map[string]any{"uriTemplate": item.URITemplate, "name": item.Name, "description": item.Description, mimeTypeField: item.MIMEType}
		if item.Title != "" {
			entry["title"] = item.Title
		}
		if item.Annotations != nil {
			entry["annotations"] = item.Annotations
		}
		if len(item.Icons) > 0 {
			entry["icons"] = item.Icons
		}
		items = append(items, entry)
	}
	return map[string]any{"resourceTemplates": items}
}

func (server *Server) readResource(ctx context.Context, params json.RawMessage) (any, error) {
	var input struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(params, &input); err != nil || input.URI == "" {
		return nil, protocolError{code: -32602, message: "invalid resource parameters"}
	}
	server.mu.RLock()
	item, static := server.resources[input.URI]
	var templates []ResourceTemplate
	if !static {
		templates = append([]ResourceTemplate(nil), server.templates...)
	}
	server.mu.RUnlock()
	if !static {
		for _, template := range templates {
			if variables, ok := matchTemplate(template.URITemplate, input.URI); ok {
				var err error
				item, err = template.Handler(ctx, ResourceRequest{URI: input.URI, Variables: variables})
				if err != nil {
					return nil, err
				}
				static = true
				break
			}
		}
	}
	if !static {
		code := legacyErrorResourceNotFound
		if request, ok := RequestFromContext(ctx); ok && request.Meta.Modern {
			code = jsonRPCErrorInvalidParams
		}
		return nil, protocolError{code: code, message: "resource not found"}
	}
	content := map[string]any{uriField: input.URI}
	if item.MIMEType != "" {
		content[mimeTypeField] = item.MIMEType
	}
	if item.Blob != nil {
		content["blob"] = base64.StdEncoding.EncodeToString(item.Blob)
	} else {
		content["text"] = item.Text
	}
	return map[string]any{"contents": []any{content}}, nil
}

func matchTemplate(template, uri string) (map[string]string, bool) {
	parts := strings.Split(template, "/")
	actual := strings.Split(uri, "/")
	if len(parts) != len(actual) {
		return nil, false
	}
	values := map[string]string{}
	for index, part := range parts {
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			value, err := url.PathUnescape(actual[index])
			if err != nil || value == "" || strings.Contains(value, "/") {
				return nil, false
			}
			values[part[1:len(part)-1]] = value
			continue
		}
		if part != actual[index] {
			return nil, false
		}
	}
	return values, true
}

func (server *Server) listPrompts() map[string]any {
	server.mu.RLock()
	defer server.mu.RUnlock()
	items := make([]any, 0, len(server.prompts))
	for _, name := range sortedKeys(server.prompts) {
		item := server.prompts[name]
		entry := map[string]any{"name": item.Name, "description": item.Description}
		if len(item.Arguments) > 0 {
			entry["arguments"] = item.Arguments
		}
		if item.Title != "" {
			entry["title"] = item.Title
		}
		if len(item.Icons) > 0 {
			entry["icons"] = item.Icons
		}
		items = append(items, entry)
	}
	return map[string]any{"prompts": items}
}

func (server *Server) getPrompt(ctx context.Context, params json.RawMessage) (any, error) {
	var input struct {
		Name      string            `json:"name"`
		Arguments map[string]string `json:"arguments"`
	}
	if err := json.Unmarshal(params, &input); err != nil || input.Name == "" {
		return nil, protocolError{code: -32602, message: "invalid prompt parameters"}
	}
	server.mu.RLock()
	prompt, ok := server.prompts[input.Name]
	server.mu.RUnlock()
	if !ok {
		return nil, protocolError{code: -32602, message: "invalid prompt name"}
	}
	messages := prompt.Messages
	if prompt.Handler != nil {
		var err error
		messages, err = prompt.Handler(ctx, input.Arguments)
		if err != nil {
			return nil, err
		}
	}
	result := make([]any, 0, len(messages))
	for _, message := range messages {
		if message.Role != "user" && message.Role != "assistant" {
			return nil, protocolError{code: -32603, message: "prompt message role must be user or assistant"}
		}
		content := message.Content
		if content == nil {
			content = map[string]string{"type": "text", "text": message.Text}
		}
		result = append(result, map[string]any{"role": message.Role, "content": content})
	}
	response := map[string]any{"messages": result}
	if prompt.Description != "" {
		response["description"] = prompt.Description
	}
	return response, nil
}
