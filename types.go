/*
 *  Copyright (c) 2026 Mikhail Knyazhev <markus621@yandex.com>. All rights reserved.
 *  Use of this source code is governed by a BSD 3-Clause license that can be found in the LICENSE file.
 */

// Package mcp implements a small, stdlib-only server for MCP 2026-07-28 and
// the legacy 2025-11-25 protocol era.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	// ErrUnauthorized tells a transport that the caller must authenticate.
	ErrUnauthorized = errors.New("mcp: unauthorized")
	// ErrForbidden tells a transport that the caller is authenticated but may not act.
	ErrForbidden = errors.New("mcp: forbidden")
	// ErrStarted is returned when a registry is changed after it is sealed.
	ErrStarted = errors.New("mcp: server already started")
)

// ServerInfo identifies a server during discovery or legacy initialization.
type ServerInfo struct {
	Name         string
	Title        string
	Version      string
	Description  string
	Instructions string
	WebsiteURL   string
	Icons        []Icon
}

// Icon describes an icon advertised by an MCP implementation or capability.
type Icon struct {
	Src      string   `json:"src"`
	MIMEType string   `json:"mimeType,omitempty"`
	Theme    string   `json:"theme,omitempty"`
	Sizes    []string `json:"sizes,omitempty"`
}

// RequestMeta is transport-provided request information available to middleware.
type RequestMeta struct {
	Transport string
	Headers   map[string]string
	// ParameterHeaders contains Streamable HTTP Mcp-Param-* header values,
	// grouped by their lower-case parameter name. Other transports leave it nil.
	ParameterHeaders map[string][]string
	SessionID        string
	// ProtocolVersion is the version declared by this request, when present.
	ProtocolVersion string
	// ClientInfo contains the per-request identity metadata for modern MCP.
	ClientInfo map[string]any
	// ClientCapabilities contains the per-request capability metadata for modern MCP.
	ClientCapabilities map[string]any
	// LogLevel is the per-request minimum log severity requested by a modern client.
	LogLevel *LogLevel
	// Modern reports that the request uses the per-request metadata protocol era.
	Modern bool
	// Notify sends notifications on the active request or legacy connection.
	Notify NotificationSender
	// Call sends legacy server-initiated JSON-RPC requests to the client.
	Call ClientCaller
}

// NotificationSender sends a JSON-RPC notification on the active connection.
type NotificationSender func(context.Context, string, any) error

// ClientCaller sends a server-initiated JSON-RPC request to a connected legacy
// client. Modern requests use multi-round-trip results instead.
type ClientCaller func(context.Context, string, any) (json.RawMessage, error)

// Request is the parsed JSON-RPC request passed through middleware.
type Request struct {
	// ID is the request identifier, empty for notifications.
	ID             json.RawMessage
	Method         string
	Params         json.RawMessage
	InputResponses map[string]json.RawMessage
	RequestState   string
	Meta           RequestMeta
}

// InputRequest asks the client for additional input as part of a modern
// multi-round-trip request.
type InputRequest struct {
	Method string `json:"method"`
	Params any    `json:"params"`
}

// InputRequiredError returns an MRTR result from tools/call, resources/read,
// or prompts/get. Applications must protect requestState against tampering
// whenever it influences authorization or business logic.
type InputRequiredError struct {
	InputRequests map[string]InputRequest
	RequestState  string
}

func (err InputRequiredError) Error() string { return "mcp: additional client input is required" }

type requestContextKey struct{}

// RequestFromContext retrieves the current MCP request from a handler context.
// It enables typed tool/resource handlers to use client features such as
// sampling and elicitation without changing their existing signatures.
func RequestFromContext(ctx context.Context) (Request, bool) {
	if ctx == nil {
		return Request{}, false
	}
	request, ok := ctx.Value(requestContextKey{}).(Request)
	return request, ok
}

// ProgressToken is an opaque token supplied by a client for progress updates.
// It is encoded as either a string or a number by the JSON-RPC protocol.
type ProgressToken any

// SendProgress reports progress for the current request when the transport
// supports client notifications.
func (request Request) SendProgress(ctx context.Context, token ProgressToken, progress float64, total *float64, message string) error {
	params := map[string]any{"progressToken": token, "progress": progress}
	if total != nil {
		params["total"] = *total
	}
	if message != "" {
		params["message"] = message
	}
	return request.SendNotification(ctx, "notifications/progress", params)
}

// Log sends a notifications/message log entry to the client.
func (request Request) Log(ctx context.Context, level LogLevel, data any, logger string) error {
	params := map[string]any{"level": level, "data": data}
	if logger != "" {
		params["logger"] = logger
	}
	return request.SendNotification(ctx, "notifications/message", params)
}

// SendNotification sends a notification when the transport supports it.
func (request Request) SendNotification(ctx context.Context, method string, params any) error { //nolint:nestif // modern notifications are filtered by type and request metadata
	if request.Meta.Notify == nil {
		return errors.New("mcp: client notifications are unavailable")
	}
	//nolint:nestif // modern request notification filtering is deliberately centralized
	if request.Meta.Modern {
		switch method {
		case "notifications/progress":
		case "notifications/message":
			if request.Meta.LogLevel == nil {
				return nil
			}
			var message struct {
				Level LogLevel `json:"level"`
			}
			encoded, err := json.Marshal(params)
			if err != nil {
				return err
			}
			if err := json.Unmarshal(encoded, &message); err != nil {
				return err
			}
			if !validLogLevel(message.Level) {
				return nil
			}
			if logLevelOrder(message.Level) < logLevelOrder(*request.Meta.LogLevel) {
				return nil
			}
		default:
			return errors.New("mcp: modern request notifications are limited to progress and message")
		}
	}
	return request.Meta.Notify(ctx, method, params)
}

// CallClient sends a request to a connected legacy MCP client. Modern servers
// use InputRequiredError to request client input through MRTR.
func (request Request) CallClient(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if request.Meta.Call == nil {
		return nil, errors.New("mcp: client requests are unavailable")
	}
	return request.Meta.Call(ctx, method, params)
}

// Handler processes one MCP request.
type Handler func(context.Context, Request) (any, error)

// Middleware wraps every MCP request, including initialize and list methods.
type Middleware func(Handler) Handler

// RequestObserver receives completed, successfully parsed MCP requests.
// Observers run synchronously and should return quickly.
type RequestObserver func(context.Context, Request, time.Duration)

// Option configures a Server.
type Option func(*Server) error

// WithCapabilities sets additional server capability metadata advertised by
// server/discover in the modern protocol and by initialize in legacy mode.
func WithCapabilities(capabilities map[string]any) Option {
	return func(server *Server) error {
		server.capabilities = mapsClone(capabilities)
		return nil
	}
}

// WithMiddleware appends middleware to the request chain. Middleware run in
// the order in which options are supplied.
func WithMiddleware(middleware ...Middleware) Option {
	return func(server *Server) error {
		for _, item := range middleware {
			if item == nil {
				return errors.New("mcp: nil middleware")
			}
			server.middleware = append(server.middleware, item)
		}
		return nil
	}
}

// WithRequestObserver appends observers invoked after each parsed request.
func WithRequestObserver(observers ...RequestObserver) Option {
	return func(server *Server) error {
		for _, observer := range observers {
			if observer == nil {
				return errors.New("mcp: nil request observer")
			}
			server.observers = append(server.observers, observer)
		}
		return nil
	}
}

// Server is a transport-independent MCP server. Register all catalog entries
// before serving; the first request seals the registry.
type Server struct {
	info ServerInfo

	mu                     sync.RWMutex
	started                bool
	middleware             []Middleware
	observers              []RequestObserver
	tools                  map[string]tool
	resources              map[string]Resource
	templates              []ResourceTemplate
	prompts                map[string]Prompt
	active                 map[activeRequestKey]*activeRequest
	capabilities           map[string]any
	peers                  map[string]peer
	modernSubscriptions    map[uint64]modernSubscription
	nextModernSubscription uint64
	tasks                  map[string]*taskRecord
	subscriptions          map[string]map[string]struct{}
	logLevel               LogLevel
}

func mapsClone(input map[string]any) map[string]any {
	return mapsCloneDepth(input, 0)
}

const maxMetadataCloneDepth = 64

func mapsCloneDepth(input map[string]any, depth int) map[string]any {
	if input == nil {
		return nil
	}
	output := make(map[string]any, len(input))
	for key, value := range input {
		output[key] = cloneMetadataValue(value, depth+1)
	}
	return output
}

func cloneMetadataValue(value any, depth int) any {
	if depth > maxMetadataCloneDepth {
		return value
	}
	switch typed := value.(type) {
	case map[string]any:
		return mapsCloneDepth(typed, depth)
	case []any:
		output := make([]any, len(typed))
		for index, item := range typed {
			output[index] = cloneMetadataValue(item, depth+1)
		}
		return output
	case []string:
		return slices.Clone(typed)
	case []Icon:
		return cloneIcons(typed)
	default:
		return value
	}
}

func cloneIcons(input []Icon) []Icon {
	if input == nil {
		return nil
	}
	output := make([]Icon, len(input))
	for index, icon := range input {
		output[index] = icon
		output[index].Sizes = slices.Clone(icon.Sizes)
	}
	return output
}

// New creates a Server identified by info.
func New(info ServerInfo, options ...Option) (*Server, error) {
	if strings.TrimSpace(info.Name) == "" {
		return nil, errors.New("mcp: server name is required")
	}
	if strings.TrimSpace(info.Version) == "" {
		return nil, errors.New("mcp: server version is required")
	}
	server := &Server{
		info:                info,
		tools:               map[string]tool{},
		resources:           map[string]Resource{},
		prompts:             map[string]Prompt{},
		active:              map[activeRequestKey]*activeRequest{},
		peers:               map[string]peer{},
		modernSubscriptions: map[uint64]modernSubscription{},
		tasks:               map[string]*taskRecord{},
		subscriptions:       map[string]map[string]struct{}{},
	}
	server.info.Icons = cloneIcons(info.Icons)
	for _, option := range options {
		if option == nil {
			return nil, errors.New("mcp: nil option")
		}
		if err := option(server); err != nil {
			return nil, err
		}
	}
	return server, nil
}

func (server *Server) seal() {
	server.mu.Lock()
	server.started = true
	server.mu.Unlock()
}

func (server *Server) registerTool(item tool) error {
	server.mu.Lock()
	defer server.mu.Unlock()
	if server.started {
		return ErrStarted
	}
	if _, exists := server.tools[item.name]; exists {
		return fmt.Errorf("mcp: duplicate tool %q", item.name)
	}
	server.tools[item.name] = item
	return nil
}

type tool struct {
	name         string
	title        string
	description  string
	inputSchema  map[string]any
	outputSchema map[string]any
	annotations  *ToolAnnotations
	icons        []Icon
	taskSupport  string
	call         func(context.Context, json.RawMessage) (any, error)
}

// ToolAnnotations contains optional behavioral hints for a tool. Hints are
// advisory and must not be treated as a security boundary by clients.
type ToolAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

// ToolOptions configures optional metadata exposed in tools/list.
type ToolOptions struct {
	Title        string
	Icons        []Icon
	Annotations  *ToolAnnotations
	OutputSchema map[string]any
	TaskSupport  string
}

func cloneToolOptions(options ToolOptions) ToolOptions {
	options.Icons = cloneIcons(options.Icons)
	if options.Annotations != nil {
		annotations := *options.Annotations
		annotations.ReadOnlyHint = cloneBoolPointer(annotations.ReadOnlyHint)
		annotations.DestructiveHint = cloneBoolPointer(annotations.DestructiveHint)
		annotations.IdempotentHint = cloneBoolPointer(annotations.IdempotentHint)
		annotations.OpenWorldHint = cloneBoolPointer(annotations.OpenWorldHint)
		options.Annotations = &annotations
	}
	options.OutputSchema = mapsClone(options.OutputSchema)
	return options
}

func cloneBoolPointer(input *bool) *bool {
	if input == nil {
		return nil
	}
	value := *input
	return &value
}

// ToolHandler processes typed input and produces typed output.
type ToolHandler[In any, Out any] func(context.Context, In) (Out, error)

// RegisterTool adds a typed MCP tool. In must be a pointer to a struct. Input
// and output values are encoded with encoding/json, including any custom JSON
// methods implemented by their types.
func RegisterTool[In any, Out any](server *Server, name, description string, handler ToolHandler[In, Out]) error {
	return RegisterToolWithOptions[In, Out](server, name, description, ToolOptions{}, handler)
}

// RegisterToolWithOptions adds a typed tool with optional annotations, icons,
// and a JSON Schema for structured output. In must be a pointer to a struct;
// input and output values are encoded with encoding/json.
func RegisterToolWithOptions[In any, Out any](server *Server, name, description string, options ToolOptions, handler ToolHandler[In, Out]) error {
	if server == nil {
		return errors.New("mcp: nil server")
	}
	if strings.TrimSpace(name) == "" || handler == nil {
		return errors.New("mcp: tool name and handler are required")
	}
	typeOfInput := reflect.TypeFor[In]()
	schema, err := schemaFor(typeOfInput)
	if err != nil {
		return fmt.Errorf("mcp: tool %q schema: %w", name, err)
	}
	options = cloneToolOptions(options)
	if options.TaskSupport != "" && options.TaskSupport != "forbidden" && options.TaskSupport != "optional" && options.TaskSupport != "required" {
		return fmt.Errorf("mcp: tool %q has invalid task support %q", name, options.TaskSupport)
	}
	if options.TaskSupport == "" {
		options.TaskSupport = "optional"
	}
	if options.OutputSchema == nil {
		if outputSchema, outputErr := schemaFor(reflect.TypeFor[Out]()); outputErr == nil {
			options.OutputSchema = outputSchema
		}
	}
	if options.OutputSchema != nil {
		options.OutputSchema = mapsClone(options.OutputSchema)
	}
	return server.registerTool(tool{
		name: name, title: options.Title, description: description, inputSchema: schema,
		outputSchema: options.OutputSchema, annotations: options.Annotations, icons: options.Icons, taskSupport: options.TaskSupport,
		call: func(ctx context.Context, raw json.RawMessage) (any, error) {
			value := reflect.New(typeOfInput.Elem()).Interface()
			input, ok := value.(In)
			if !ok {
				return nil, fmt.Errorf("mcp: tool %q input must be a pointer to struct", name)
			}
			if err := json.Unmarshal(raw, input); err != nil {
				return nil, fmt.Errorf("invalid tool arguments: %w", err)
			}
			output, err := handler(ctx, input)
			if err != nil {
				return nil, err
			}
			encoded, err := json.Marshal(output)
			if err != nil {
				return nil, fmt.Errorf("encoding tool result: %w", err)
			}
			var structured any
			if err := json.Unmarshal(encoded, &structured); err != nil {
				return nil, fmt.Errorf("decoding tool result: %w", err)
			}
			return map[string]any{ //nolint:goconst // protocol field names
				"content":           []any{map[string]any{"type": "text", "text": string(encoded)}}, //nolint:goconst // protocol field name
				"structuredContent": structured,
			}, nil
		},
	})
}

func schemaFor(value reflect.Type) (map[string]any, error) {
	if value.Kind() != reflect.Pointer || value.Elem().Kind() != reflect.Struct {
		return nil, errors.New("model must be a pointer to struct")
	}
	schema, err := schemaForType(value, map[reflect.Type]bool{})
	if err != nil {
		return nil, err
	}
	if err := validateToolHeaderAnnotations(schema); err != nil {
		return nil, err
	}
	return schema, nil
}

func schemaForStruct(value reflect.Type, visiting map[reflect.Type]bool) (map[string]any, error) {
	properties := map[string]any{}
	required := []string{}
	for index := range value.NumField() {
		field := value.Field(index)
		if !field.IsExported() {
			continue
		}
		jsonTag := strings.Split(field.Tag.Get("json"), ",")
		name := jsonTag[0]
		if name == "-" {
			continue
		}
		if name == "" {
			name = field.Name
		}
		property, err := schemaForType(field.Type, visiting)
		if err != nil {
			return nil, fmt.Errorf("field %s: %w", field.Name, err)
		}
		if description := tagDescription(field.Tag.Get("mcp")); description != "" {
			property["description"] = description
		}
		if header, exists := tagValue(field.Tag.Get("mcp"), "header"); exists {
			property["x-mcp-header"] = header
		}
		properties[name] = property
		optional := false
		for _, option := range jsonTag[1:] {
			optional = optional || option == "omitempty"
		}
		if !optional {
			required = append(required, name)
		}
	}
	schema := map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema", "type": "object", "properties": properties, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema, nil
}

func schemaForType(value reflect.Type, visiting map[reflect.Type]bool) (map[string]any, error) {
	for value.Kind() == reflect.Pointer {
		value = value.Elem()
	}
	switch value.Kind() {
	case reflect.String:
		return map[string]any{"type": "string"}, nil
	case reflect.Bool:
		return map[string]any{"type": "boolean"}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64, reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}, nil
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}, nil
	case reflect.Slice, reflect.Array:
		if visiting[value] {
			return nil, fmt.Errorf("recursive Go type %s", value)
		}
		visiting[value] = true
		defer delete(visiting, value)
		items, err := schemaForType(value.Elem(), visiting)
		return map[string]any{"type": "array", "items": items}, err
	case reflect.Struct:
		if visiting[value] {
			return nil, fmt.Errorf("recursive Go type %s", value)
		}
		visiting[value] = true
		defer delete(visiting, value)
		return schemaForStruct(value, visiting)
	default:
		return nil, fmt.Errorf("unsupported Go type %s", value)
	}
}

func tagDescription(tag string) string {
	description, _ := tagValue(tag, "description")
	return description
}

func tagValue(tag, key string) (string, bool) {
	for _, item := range strings.Split(tag, ",") {
		name, value, found := strings.Cut(item, "=")
		if found && name == key {
			return value, true
		}
	}
	return "", false
}

func validateToolHeaderAnnotations(schema map[string]any) error {
	return visitToolHeaderSchema(schema, true, map[string]struct{}{})
}

func visitToolHeaderSchema(value any, reachable bool, seen map[string]struct{}) error {
	switch item := value.(type) {
	case map[string]any:
		if err := validateToolHeaderAnnotation(item, reachable, seen); err != nil {
			return err
		}
		return visitToolHeaderSchemaChildren(item, reachable, seen)
	case []any:
		for _, child := range item {
			if err := visitToolHeaderSchema(child, false, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateToolHeaderAnnotation(schema map[string]any, reachable bool, seen map[string]struct{}) error {
	rawName, exists := schema["x-mcp-header"]
	if !exists {
		return nil
	}
	name, nameOK := rawName.(string)
	kind, typeOK := schema["type"].(string)
	if !reachable || !nameOK || !validHeaderFieldName(name) || !typeOK || kind != "string" && kind != "integer" && kind != "boolean" {
		return errors.New("mcp: invalid x-mcp-header annotation")
	}
	key := strings.ToLower(name)
	if _, duplicate := seen[key]; duplicate {
		return errors.New("mcp: duplicate x-mcp-header annotation")
	}
	seen[key] = struct{}{}
	return nil
}

func visitToolHeaderSchemaChildren(schema map[string]any, reachable bool, seen map[string]struct{}) error {
	for key, child := range schema {
		if key == "properties" {
			properties, ok := child.(map[string]any)
			if !ok {
				return errors.New("mcp: invalid input schema properties")
			}
			for _, property := range properties {
				if err := visitToolHeaderSchema(property, reachable, seen); err != nil {
					return err
				}
			}
			continue
		}
		if err := visitToolHeaderSchema(child, false, seen); err != nil {
			return err
		}
	}
	return nil
}

func validHeaderFieldName(value string) bool {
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

func sortedKeys[T any](items map[string]T) []string {
	keys := make([]string, 0, len(items))
	for key := range items {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
