/*
 *  Copyright (c) 2026 Mikhail Knyazhev <markus621@yandex.com>. All rights reserved.
 *  Use of this source code is governed by a BSD 3-Clause license that can be found in the LICENSE file.
 */

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strings"
)

const modernProtocolVersion = "2026-07-28"

const (
	methodServerDiscover      = "server/discover"
	methodResourcesRead       = "resources/read"
	resultTypeComplete        = "complete"
	resultTypeInputRequired   = "input_required"
	jsonSchemaTypeString      = "string"
	jsonSchemaTypeNumber      = "number"
	jsonSchemaTypeInteger     = "integer"
	jsonSchemaTypeBoolean     = "boolean"
	protocolVersionMetaKey    = "io.modelcontextprotocol/protocolVersion"
	clientInfoMetaKey         = "io.modelcontextprotocol/clientInfo"
	clientCapabilitiesMetaKey = "io.modelcontextprotocol/clientCapabilities"
	logLevelMetaKey           = "io.modelcontextprotocol/logLevel"
	serverInfoMetaKey         = "io.modelcontextprotocol/serverInfo"
	subscriptionIDMetaKey     = "io.modelcontextprotocol/subscriptionId"
)

type modernSubscription struct {
	id           json.RawMessage
	tools        bool
	resources    bool
	prompts      bool
	resourceURIs map[string]struct{}
	notify       NotificationSender
}

func (server *Server) listen(ctx context.Context, request Request) (any, error) { //nolint:revive // filtering, acknowledgement, and teardown form one ordered subscription flow
	if request.Meta.Notify == nil {
		return nil, errors.New("mcp: transport does not support subscriptions")
	}
	var input struct {
		Notifications struct {
			ToolsListChanged      bool     `json:"toolsListChanged"`
			ResourcesListChanged  bool     `json:"resourcesListChanged"`
			PromptsListChanged    bool     `json:"promptsListChanged"`
			ResourceSubscriptions []string `json:"resourceSubscriptions"`
		} `json:"notifications"`
	}
	if err := json.Unmarshal(request.Params, &input); err != nil {
		return nil, protocolError{code: -32602, message: "invalid subscription parameters"}
	}
	id := request.ID
	if len(id) == 0 {
		return nil, protocolError{code: -32600, message: "subscription request ID is required"}
	}
	capabilities := server.modernCapabilities()
	supportsTools := capabilityEnabled(capabilities, "tools", "listChanged")
	supportsResourcesList := capabilityEnabled(capabilities, "resources", "listChanged")
	supportsResourceUpdates := capabilityEnabled(capabilities, "resources", "subscribe")
	supportsPrompts := capabilityEnabled(capabilities, "prompts", "listChanged")
	resources := make(map[string]struct{})
	server.mu.RLock()
	for uri := range server.resources {
		resources[uri] = struct{}{}
	}
	templates := append([]ResourceTemplate(nil), server.templates...)
	server.mu.RUnlock()
	uris := make(map[string]struct{}, len(input.Notifications.ResourceSubscriptions))
	for _, uri := range input.Notifications.ResourceSubscriptions {
		if uri == "" {
			return nil, protocolError{code: -32602, message: "resource subscription URI is required"}
		}
		if supportsResourceUpdates {
			if _, exists := resources[uri]; exists {
				uris[uri] = struct{}{}
				continue
			}
			for _, template := range templates {
				if _, matches := matchTemplate(template.URITemplate, uri); matches {
					uris[uri] = struct{}{}
					break
				}
			}
		}
	}
	subscription := modernSubscription{id: id, tools: input.Notifications.ToolsListChanged && supportsTools, resources: input.Notifications.ResourcesListChanged && supportsResourcesList, prompts: input.Notifications.PromptsListChanged && supportsPrompts, resourceURIs: uris, notify: request.Meta.Notify}
	accepted := map[string]any{}
	if subscription.tools {
		accepted["toolsListChanged"] = true
	}
	if subscription.resources {
		accepted["resourcesListChanged"] = true
	}
	if subscription.prompts {
		accepted["promptsListChanged"] = true
	}
	if len(uris) > 0 {
		acceptedURIs := make([]string, 0, len(uris))
		for uri := range uris {
			acceptedURIs = append(acceptedURIs, uri)
		}
		sort.Strings(acceptedURIs)
		accepted["resourceSubscriptions"] = acceptedURIs
	}
	ack := map[string]any{"_meta": map[string]any{subscriptionIDMetaKey: id}, "notifications": accepted}
	server.mu.Lock()
	// Keep catalog notifications from racing ahead of this acknowledgement.
	// notifyModern acquires RLock and will see the subscription only after the
	// acknowledgement has been queued on the transport.
	if err := request.Meta.Notify(ctx, "notifications/subscriptions/acknowledged", ack); err != nil {
		server.mu.Unlock()
		return nil, err
	}
	server.nextModernSubscription++
	key := server.nextModernSubscription
	server.modernSubscriptions[key] = subscription
	server.mu.Unlock()
	defer func() {
		server.mu.Lock()
		delete(server.modernSubscriptions, key)
		server.mu.Unlock()
	}()
	<-ctx.Done()
	if errors.Is(context.Cause(ctx), errClientCancelled) {
		return nil, errNoResponse
	}
	return map[string]any{"_meta": map[string]any{subscriptionIDMetaKey: id}}, nil
}

func capabilityEnabled(capabilities map[string]any, name, feature string) bool {
	capability, ok := capabilities[name].(map[string]any)
	if !ok {
		return false
	}
	enabled, ok := capability[feature].(bool)
	return ok && enabled
}

func (server *Server) notifyModern(ctx context.Context, method string, params any) (int, error) {
	server.mu.RLock()
	items := make([]modernSubscription, 0, len(server.modernSubscriptions))
	for _, item := range server.modernSubscriptions {
		if item.matches(method, params) {
			items = append(items, item)
		}
	}
	server.mu.RUnlock()
	var firstErr error
	for _, item := range items {
		payload, ok := params.(map[string]any)
		if !ok {
			payload = map[string]any{}
		} else {
			payload = mapsClone(payload)
		}
		meta, ok := payload["_meta"].(map[string]any)
		if ok {
			meta = mapsClone(meta)
		}
		if meta == nil {
			meta = map[string]any{}
		}
		meta[subscriptionIDMetaKey] = item.id
		payload["_meta"] = meta
		if err := item.notify(ctx, method, payload); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return len(items), firstErr
}

func (subscription modernSubscription) matches(method string, params any) bool {
	switch method {
	case "notifications/tools/list_changed":
		return subscription.tools
	case "notifications/resources/list_changed":
		return subscription.resources
	case "notifications/prompts/list_changed":
		return subscription.prompts
	case "notifications/resources/updated":
		values, ok := params.(map[string]any)
		if !ok {
			return false
		}
		uri, ok := values["uri"].(string)
		if !ok {
			return false
		}
		_, subscribed := subscription.resourceURIs[uri]
		return subscribed
	default:
		return false
	}
}

func validModernRequestID(id json.RawMessage) bool {
	if len(id) == 0 {
		return false
	}
	if id[0] == '"' {
		var text string
		return json.Unmarshal(id, &text) == nil
	}
	value := string(id)
	if value == "0" || value == "-0" {
		return true
	}
	value = strings.TrimPrefix(value, "-")
	if value == "" || value[0] == '0' {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

func requestProtocolMeta(params json.RawMessage) (RequestMeta, bool, error) {
	var input struct {
		Meta map[string]json.RawMessage `json:"_meta"`
	}
	if len(params) == 0 {
		return RequestMeta{}, false, nil
	}
	if err := json.Unmarshal(params, &input); err != nil {
		return RequestMeta{}, false, protocolError{code: -32602, message: "invalid request metadata"}
	}
	if input.Meta == nil {
		return RequestMeta{}, false, nil
	}
	versionRaw, hasVersion := input.Meta[protocolVersionMetaKey]
	_, hasClientInfo := input.Meta[clientInfoMetaKey]
	_, hasClientCapabilities := input.Meta[clientCapabilitiesMetaKey]
	if !hasVersion && !hasClientInfo && !hasClientCapabilities {
		return RequestMeta{}, false, nil
	}
	if !hasVersion {
		return RequestMeta{}, true, protocolError{code: -32602, message: "protocolVersion metadata is required"}
	}
	var version string
	if json.Unmarshal(versionRaw, &version) != nil || version == "" {
		return RequestMeta{}, true, protocolError{code: -32602, message: "invalid protocol version metadata"}
	}
	if version != modernProtocolVersion {
		return RequestMeta{}, true, unsupportedProtocolVersionError(version)
	}
	var capabilities map[string]any
	capabilitiesRaw, exists := input.Meta[clientCapabilitiesMetaKey]
	if !exists || json.Unmarshal(capabilitiesRaw, &capabilities) != nil || capabilities == nil {
		return RequestMeta{}, true, protocolError{code: -32602, message: "clientCapabilities metadata is required"}
	}
	meta := RequestMeta{ProtocolVersion: version, ClientCapabilities: capabilities, Modern: true}
	if clientInfoRaw, exists := input.Meta[clientInfoMetaKey]; exists {
		if json.Unmarshal(clientInfoRaw, &meta.ClientInfo) != nil || meta.ClientInfo == nil {
			return RequestMeta{}, true, protocolError{code: -32602, message: "invalid clientInfo metadata"}
		}
		name, nameOK := meta.ClientInfo["name"].(string)
		if !nameOK || name == "" {
			return RequestMeta{}, true, protocolError{code: -32602, message: "clientInfo.name is required"}
		}
		clientVersion, versionOK := meta.ClientInfo["version"].(string)
		if !versionOK || clientVersion == "" {
			return RequestMeta{}, true, protocolError{code: -32602, message: "clientInfo.version is required"}
		}
	}
	if rawLogLevel, exists := input.Meta[logLevelMetaKey]; exists {
		var level LogLevel
		if json.Unmarshal(rawLogLevel, &level) != nil || !validLogLevel(level) {
			return RequestMeta{}, true, protocolError{code: -32602, message: "invalid logLevel metadata"}
		}
		meta.LogLevel = &level
	}
	return meta, true, nil
}

func unsupportedProtocolVersionError(requested string) error {
	return protocolErrorData{code: -32022, message: "Unsupported protocol version", data: map[string]any{
		"supported": []string{modernProtocolVersion, "2025-11-25"},
		"requested": requested,
	}}
}

type protocolErrorData struct {
	code    int
	message string
	data    any
}

func (err protocolErrorData) Error() string { return err.message }

func (server *Server) discover() map[string]any {
	result := map[string]any{
		"resultType":        resultTypeComplete,
		"supportedVersions": []string{modernProtocolVersion, "2025-11-25"},
		"capabilities":      server.modernCapabilities(),
		"_meta":             map[string]any{serverInfoMetaKey: server.modernServerInfo()},
	}
	if server.info.Instructions != "" {
		result["instructions"] = server.info.Instructions
	}
	return result
}

func (server *Server) modernCapabilities() map[string]any {
	server.mu.RLock()
	defer server.mu.RUnlock()
	capabilities := mapsClone(server.capabilities)
	if capabilities == nil {
		capabilities = map[string]any{}
	}
	// These names describe legacy core features. Modern Tasks are an optional
	// extension and logging is negotiated per request through _meta.logLevel.
	delete(capabilities, "tasks")
	delete(capabilities, "logging")
	if rawExtensions, ok := capabilities["extensions"].(map[string]any); ok {
		extensions := mapsClone(rawExtensions)
		delete(extensions, "io.modelcontextprotocol/tasks")
		if len(extensions) == 0 {
			delete(capabilities, "extensions")
		} else {
			capabilities["extensions"] = extensions
		}
	}
	if len(server.tools) > 0 {
		capabilities["tools"] = map[string]any{"listChanged": true}
	}
	if len(server.resources) > 0 || len(server.templates) > 0 {
		capabilities["resources"] = map[string]any{"listChanged": true, "subscribe": true}
	}
	if len(server.prompts) > 0 {
		capabilities["prompts"] = map[string]any{"listChanged": true}
	}
	return capabilities
}

func modernResult(method string, result any, serverInfo map[string]any) (any, error) {
	return modernResultWithInput(method, result, serverInfo, false)
}

func modernResultWithInput(method string, result any, serverInfo map[string]any, allowInputRequired bool) (any, error) {
	value, ok := result.(map[string]any)
	if ok {
		// Result decoration belongs to the protocol layer. Do not mutate a map
		// owned or reused by an application handler across concurrent requests.
		value = mapsClone(value)
	} else {
		encoded, err := json.Marshal(result)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(encoded, &value); err != nil || value == nil {
			return nil, errors.New("mcp: modern MCP result must be an object")
		}
	}
	if resultType, exists := value["resultType"]; !exists {
		value["resultType"] = resultTypeComplete
	} else if resultType != resultTypeComplete && (!allowInputRequired || resultType != resultTypeInputRequired) {
		return nil, errors.New("mcp: invalid modern resultType")
	}
	meta, ok := value["_meta"].(map[string]any)
	if ok {
		meta = mapsClone(meta)
	}
	if meta == nil {
		meta = map[string]any{}
		value["_meta"] = meta
	} else {
		value["_meta"] = meta
	}
	if _, exists := meta[serverInfoMetaKey]; !exists {
		meta[serverInfoMetaKey] = serverInfo
	}
	if value["resultType"] == resultTypeComplete && modernCacheableMethod(method) {
		if ttl, exists := value["ttlMs"]; !exists || !validCacheTTL(ttl) {
			value["ttlMs"] = 0
		}
		if scope, ok := value["cacheScope"].(string); !ok || scope != "public" && scope != "private" {
			value["cacheScope"] = "private"
		}
	}
	return value, nil
}

func modernCacheableMethod(method string) bool {
	switch method {
	case methodServerDiscover, "tools/list", "prompts/list", "resources/list", methodResourcesRead, "resources/templates/list":
		return true
	default:
		return false
	}
}

func validCacheTTL(value any) bool {
	encoded, err := json.Marshal(value)
	if err != nil {
		return false
	}
	var ttl json.Number
	decoder := json.NewDecoder(strings.NewReader(string(encoded)))
	decoder.UseNumber()
	if decoder.Decode(&ttl) != nil {
		return false
	}
	integer, err := ttl.Int64()
	return err == nil && integer >= 0
}

func (server *Server) modernServerInfo() map[string]any {
	info := map[string]any{"name": server.info.Name, "version": server.info.Version}
	if server.info.Title != "" {
		info["title"] = server.info.Title
	}
	if server.info.Description != "" {
		info["description"] = server.info.Description
	}
	if server.info.WebsiteURL != "" {
		info["websiteUrl"] = server.info.WebsiteURL
	}
	if len(server.info.Icons) > 0 {
		info["icons"] = server.info.Icons
	}
	return info
}

func inputRequiredResult(method string, required InputRequiredError, capabilities map[string]any) (map[string]any, error) {
	switch method {
	case "tools/call", methodResourcesRead, "prompts/get":
	default:
		return nil, protocolError{code: -32603, message: "MRTR is not supported for this method"}
	}
	if len(required.InputRequests) == 0 && required.RequestState == "" {
		return nil, protocolError{code: -32603, message: "InputRequiredResult requires inputRequests or requestState"}
	}
	result := map[string]any{"resultType": resultTypeInputRequired}
	if len(required.InputRequests) > 0 {
		inputRequests := make(map[string]InputRequest, len(required.InputRequests))
		for id, request := range required.InputRequests {
			if strings.TrimSpace(id) == "" {
				return nil, protocolError{code: -32603, message: "invalid MRTR input request"}
			}
			normalized, capability, err := normalizeMRTRInputRequest(request)
			if err != nil {
				return nil, err
			}
			inputRequests[id] = normalized
			if !clientSupportsRequiredCapability(capabilities, capability) {
				return nil, missingRequiredCapabilityError(capability)
			}
		}
		result["inputRequests"] = inputRequests
	}
	if required.RequestState != "" {
		result["requestState"] = required.RequestState
	}
	return result, nil
}

func missingRequiredCapabilityError(required map[string]any) error {
	capabilityNames := sortedKeys(required)
	name := "client"
	if len(capabilityNames) > 0 {
		name = capabilityNames[0]
	}
	return protocolErrorData{code: -32021, message: "Server requires the " + name + " capability for this request", data: map[string]any{"requiredCapabilities": required}}
}

func normalizeMRTRInputRequest(request InputRequest) (InputRequest, map[string]any, error) {
	encodedParams, err := json.Marshal(request.Params)
	params := map[string]any(nil)
	if err != nil || json.Unmarshal(encodedParams, &params) != nil || params == nil {
		return InputRequest{}, nil, protocolError{code: -32603, message: "MRTR input request params must be an object"}
	}
	request.Params = params
	capability := map[string]any{}
	switch request.Method {
	case "elicitation/create":
		mode, ok := params["mode"].(string)
		if !ok {
			mode = elicitationModeForm
		}
		if mode != elicitationModeForm && mode != elicitationModeURL {
			return InputRequest{}, nil, protocolError{code: -32603, message: "invalid elicitation mode in MRTR input request"}
		}
		message, ok := params["message"].(string)
		if !ok || message == "" {
			return InputRequest{}, nil, protocolError{code: -32603, message: "elicitation message is required in MRTR input request"}
		}
		if err := validateMRTRelicitation(params, mode); err != nil {
			return InputRequest{}, nil, err
		}
		capability["elicitation"] = map[string]any{mode: map[string]any{}}
	case "sampling/createMessage":
		capability["sampling"] = map[string]any{}
	case "roots/list":
		capability["roots"] = map[string]any{}
	default:
		return InputRequest{}, nil, protocolError{code: -32603, message: "unsupported MRTR input request method"}
	}
	return request, capability, nil
}

func validateMRTRelicitation(params map[string]any, mode string) error {
	if mode == elicitationModeForm {
		if !validRequestedSchema(params["requestedSchema"]) {
			return protocolError{code: -32603, message: "form elicitation requires requestedSchema"}
		}
		return nil
	}
	urlValue, ok := params["url"].(string)
	parsed, err := url.ParseRequestURI(urlValue)
	if !ok || err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return protocolError{code: -32603, message: "URL elicitation requires a valid URL"}
	}
	return nil
}

func urlElicitationInputError(err URLElicitationRequiredError) (InputRequiredError, bool) {
	requests := make(map[string]InputRequest, len(err.Elicitations))
	for index, elicitation := range err.Elicitations {
		id := elicitation.ElicitationID
		if id == "" {
			id = fmt.Sprintf("elicitation-%d", index+1)
		}
		if _, duplicate := requests[id]; duplicate {
			// Let the ordinary MRTR validation reject duplicate identifiers.
			id = ""
		}
		requests[id] = InputRequest{Method: "elicitation/create", Params: map[string]any{
			"mode": elicitationModeURL, "url": elicitation.URL, "message": elicitation.Message,
		}}
	}
	return InputRequiredError{InputRequests: requests}, true
}

func validRequestedSchema(value any) bool {
	schema, ok := value.(map[string]any)
	if !ok || schema["type"] != "object" {
		return false
	}
	properties, ok := schema["properties"].(map[string]any)
	if !ok {
		return false
	}
	for key := range schema {
		switch key {
		case "type", "properties", "required", "title", "description":
		default:
			return false
		}
	}
	for _, value := range properties {
		if !validElicitationProperty(value) {
			return false
		}
	}
	if rawRequired, exists := schema["required"]; exists {
		required, ok := rawRequired.([]any)
		if !ok {
			return false
		}
		seen := make(map[string]struct{}, len(required))
		for _, value := range required {
			name, ok := value.(string)
			if !ok {
				return false
			}
			if _, exists := properties[name]; !exists {
				return false
			}
			if _, duplicate := seen[name]; duplicate {
				return false
			}
			seen[name] = struct{}{}
		}
	}
	return true
}

func validElicitationProperty(value any) bool {
	property, ok := value.(map[string]any)
	if !ok {
		return false
	}
	typeName, ok := property["type"].(string)
	if !ok {
		return false
	}
	switch typeName {
	case jsonSchemaTypeString:
		return validStringElicitationProperty(property)
	case jsonSchemaTypeNumber, jsonSchemaTypeInteger:
		return validNumberElicitationProperty(property, typeName == jsonSchemaTypeInteger)
	case jsonSchemaTypeBoolean:
		return validBooleanElicitationProperty(property)
	case "array":
		return validArrayElicitationProperty(property)
	}
	return false
}

func validStringElicitationProperty(property map[string]any) bool {
	if !hasOnlyKeys(property, "type", "title", "description", "minLength", "maxLength", "format", "default", "enum", "oneOf") {
		return false
	}
	if format, exists := property["format"]; exists {
		value, ok := format.(string)
		if !ok || value != "email" && value != "uri" && value != "date" && value != "date-time" {
			return false
		}
	}
	for _, key := range []string{"minLength", "maxLength"} {
		if value, exists := property[key]; exists && !nonNegativeInteger(value) {
			return false
		}
	}
	if value, exists := property["default"]; exists {
		if _, ok := value.(string); !ok {
			return false
		}
	}
	if value, exists := property["enum"]; exists && !validStringEnum(value) {
		return false
	}
	if value, exists := property["oneOf"]; exists && !validTitledEnum(value) {
		return false
	}
	_, enum := property["enum"]
	_, oneOf := property["oneOf"]
	return !enum || !oneOf
}

func validNumberElicitationProperty(property map[string]any, integer bool) bool {
	if !hasOnlyKeys(property, "type", "title", "description", "minimum", "maximum", "default") {
		return false
	}
	for _, key := range []string{"minimum", "maximum", "default"} {
		if value, exists := property[key]; exists && !isNumber(value, integer) {
			return false
		}
	}
	return true
}

func validBooleanElicitationProperty(property map[string]any) bool {
	if !hasOnlyKeys(property, "type", "title", "description", "default") {
		return false
	}
	if value, exists := property["default"]; exists {
		_, ok := value.(bool)
		return ok
	}
	return true
}

func validArrayElicitationProperty(property map[string]any) bool {
	if !hasOnlyKeys(property, "type", "title", "description", "items", "minItems", "maxItems", "default") {
		return false
	}
	items, ok := property["items"].(map[string]any)
	if !ok || !validStringEnumItems(items) {
		return false
	}
	for _, key := range []string{"minItems", "maxItems"} {
		if value, exists := property[key]; exists && !nonNegativeInteger(value) {
			return false
		}
	}
	if value, exists := property["default"]; exists && !validStringList(value) {
		return false
	}
	return true
}

func hasOnlyKeys(value map[string]any, keys ...string) bool {
	allowed := keySet(keys...)
	for key := range value {
		if _, exists := allowed[key]; !exists {
			return false
		}
	}
	return true
}

func validStringEnum(value any) bool {
	values, ok := value.([]any)
	if !ok || len(values) == 0 {
		return false
	}
	seen := make(map[string]struct{}, len(values))
	for _, item := range values {
		text, ok := item.(string)
		if !ok {
			return false
		}
		if _, duplicate := seen[text]; duplicate {
			return false
		}
		seen[text] = struct{}{}
	}
	return true
}

func validTitledEnum(value any) bool {
	values, ok := value.([]any)
	if !ok || len(values) == 0 {
		return false
	}
	seen := make(map[string]struct{}, len(values))
	for _, item := range values {
		option, ok := item.(map[string]any)
		if !ok {
			return false
		}
		for key := range option {
			if key != "const" && key != "title" {
				return false
			}
		}
		constant, ok := option["const"].(string)
		if !ok {
			return false
		}
		if title, exists := option["title"]; exists {
			if _, ok := title.(string); !ok {
				return false
			}
		}
		if _, duplicate := seen[constant]; duplicate {
			return false
		}
		seen[constant] = struct{}{}
	}
	return true
}

func validStringEnumItems(items map[string]any) bool {
	for key := range items {
		if key != "type" && key != "enum" && key != "anyOf" {
			return false
		}
	}
	if typeName, exists := items["type"]; exists && typeName != jsonSchemaTypeString {
		return false
	}
	if enum, exists := items["enum"]; exists {
		if !validStringEnum(enum) {
			return false
		}
	}
	if anyOf, exists := items["anyOf"]; exists {
		if !validTitledEnum(anyOf) {
			return false
		}
	}
	_, enum := items["enum"]
	_, anyOf := items["anyOf"]
	return enum != anyOf
}

func validStringList(value any) bool {
	items, ok := value.([]any)
	if !ok {
		return false
	}
	for _, item := range items {
		if _, ok := item.(string); !ok {
			return false
		}
	}
	return true
}

func nonNegativeInteger(value any) bool {
	number, ok := value.(float64)
	return ok && number >= 0 && number <= 9007199254740991 && number == float64(int64(number))
}

func isNumber(value any, integer bool) bool {
	number, ok := value.(float64)
	return ok && !math.IsNaN(number) && !math.IsInf(number, 0) && (!integer || math.Trunc(number) == number)
}

func keySet(keys ...string) map[string]struct{} {
	result := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		result[key] = struct{}{}
	}
	return result
}

func clientSupportsRequiredCapability(capabilities, required map[string]any) bool {
	for name, requiredSettings := range required {
		clientValue, ok := capabilities[name].(map[string]any)
		if !ok || clientValue == nil {
			return false
		}
		settings, ok := requiredSettings.(map[string]any)
		if !ok {
			return false
		}
		for setting := range settings {
			if name == "elicitation" && len(clientValue) == 0 && setting == elicitationModeForm {
				continue
			}
			if _, ok := clientValue[setting].(map[string]any); !ok {
				return false
			}
		}
	}
	return true
}
