package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

const (
	pingMethod              = "ping"
	testServerName          = "test"
	testResultComplete      = "complete"
	testResultInputRequired = "input_required"
	testToolsListMethod     = "tools/list"
	testToolsCallMethod     = "tools/call"
	testPrivateCacheScope   = "private"
)

func TestUnitRegisterToolAndCall(t *testing.T) {
	server, err := New(ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	err = RegisterTool(server, "hello", "Greets a person", func(_ context.Context, input *testInput) (*testOutput, error) {
		return &testOutput{Greeting: "hello " + input.Name}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"hello","arguments":{"name":"Ada"}}}`), RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(response), `hello Ada`) || !strings.Contains(string(response), `structuredContent`) {
		t.Fatalf("unexpected response: %s", response)
	}
	list, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`), RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(list), `"required":["name"]`) || !strings.Contains(string(list), "person name") {
		t.Fatalf("unexpected schema: %s", list)
	}
}

func TestUnitHandlerPanicBecomesProtocolError(t *testing.T) {
	server, err := New(ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterTool(server, "panic", "", func(context.Context, *testInput) (*testOutput, error) {
		panic("boom")
	}); err != nil {
		t.Fatal(err)
	}
	response, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"panic","arguments":{}}}`), RequestMeta{})
	if err != nil || !strings.Contains(string(response), `"code":-32603`) {
		t.Fatalf("response=%s err=%v", response, err)
	}
}

func TestUnitMiddlewareAuthorization(t *testing.T) {
	server, err := New(ServerInfo{Name: testServerName, Version: "1"}, WithMiddleware(func(next Handler) Handler {
		return func(ctx context.Context, request Request) (any, error) {
			if request.Meta.Headers["Authorization"] == "" {
				return nil, ErrUnauthorized
			}
			return next(ctx, request)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), RequestMeta{Headers: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(response), `"code":-32001`) {
		t.Fatalf("unexpected response: %s", response)
	}
}

func TestUnitRequestObserver(t *testing.T) {
	observed := make(chan Request, 1)
	server, err := New(ServerInfo{Name: testServerName, Version: "1"}, WithRequestObserver(func(_ context.Context, request Request, duration time.Duration) {
		if duration < 0 {
			t.Fatal("negative duration")
		}
		observed <- request
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), RequestMeta{}); err != nil {
		t.Fatal(err)
	}
	request := <-observed
	if request.Method != pingMethod {
		t.Fatalf("method = %q", request.Method)
	}
}

func TestUnitRequestObserverPanicDoesNotEscape(t *testing.T) {
	server, err := New(ServerInfo{Name: testServerName, Version: "1"}, WithRequestObserver(func(context.Context, Request, time.Duration) {
		panic("observer failure")
	}))
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(response, []byte(`"result":{}`)) {
		t.Fatalf("unexpected response: %s", response)
	}
}

func TestUnitResourcesAndPrompts(t *testing.T) {
	server, _ := New(ServerInfo{Name: testServerName, Version: "1"})
	if err := server.RegisterResource(Resource{URI: "memo://one", Name: "one", Text: "content"}); err != nil {
		t.Fatal(err)
	}
	if err := server.RegisterPrompt(Prompt{Name: "welcome", Messages: []PromptMessage{{Role: "user", Text: "hello"}}}); err != nil {
		t.Fatal(err)
	}
	for _, request := range []string{`{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"memo://one"}}`, `{"jsonrpc":"2.0","id":2,"method":"prompts/get","params":{"name":"welcome"}}`} {
		response, err := server.ServeJSON(t.Context(), []byte(request), RequestMeta{})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(response), `"error"`) {
			t.Fatalf("unexpected response: %s", response)
		}
	}
}

func TestUnitRejectsRegistrationAfterRequest(t *testing.T) {
	server, _ := New(ServerInfo{Name: testServerName, Version: "1"})
	_, _ = server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), RequestMeta{})
	err := server.RegisterResource(Resource{URI: "memo://one", Name: "one", Text: "content"})
	if !errors.Is(err, ErrStarted) {
		t.Fatalf("got %v, want ErrStarted", err)
	}
}

func TestUnitRegisterToolRejectsRecursiveInput(t *testing.T) {
	server, err := New(ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	err = RegisterTool(server, "recursive", "", func(_ context.Context, _ *recursiveInput) (*testOutput, error) {
		return &testOutput{}, nil
	})
	if err == nil || !strings.Contains(err.Error(), "recursive Go type") {
		t.Fatalf("got %v, want recursive type error", err)
	}
}

func TestUnitRegisterPromptCopiesSlices(t *testing.T) {
	const changed = "changed"
	server, err := New(ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	arguments := []PromptArgument{{Name: "name"}}
	messages := []PromptMessage{{Role: "user", Text: "original"}}
	if err := server.RegisterPrompt(Prompt{Name: "welcome", Arguments: arguments, Messages: messages}); err != nil {
		t.Fatal(err)
	}
	arguments[0].Name = changed
	messages[0].Text = changed

	response, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"welcome"}}`), RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(response), "original") || strings.Contains(string(response), "changed") {
		t.Fatalf("prompt changed after registration: %s", response)
	}
	listing, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":2,"method":"prompts/list"}`), RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(listing), `"name":"name"`) || strings.Contains(string(listing), `"name":"changed"`) {
		t.Fatalf("prompt arguments changed after registration: %s", listing)
	}

	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			default:
				arguments[0].Name = changed
				messages[0].Text = changed
			}
		}
	}()
	for range 100 {
		if _, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":3,"method":"prompts/list"}`), RequestMeta{}); err != nil {
			close(done)
			<-stopped
			t.Fatal(err)
		}
	}
	close(done)
	<-stopped
}

func TestUnitRejectsInvalidJSONRPCIDAndParams(t *testing.T) {
	server, err := New(ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	for _, payload := range []string{
		`{"jsonrpc":"2.0","id":{},"method":"ping"}`,
		`{"jsonrpc":"2.0","id":1,"method":"ping","params":[]}`,
	} {
		response, err := server.ServeJSON(t.Context(), []byte(payload), RequestMeta{})
		if err != nil || !strings.Contains(string(response), `"code":-32600`) {
			t.Fatalf("payload %s: response=%s err=%v", payload, response, err)
		}
	}
}

func TestUnitModernDiscoveryAndResultMetadata(t *testing.T) {
	server, err := New(ServerInfo{Name: "modern-server", Version: "1"}, WithCapabilities(map[string]any{
		"tasks": map[string]any{}, "logging": map[string]any{},
		"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}, "example.test/custom": map[string]any{}},
	}))
	if err != nil {
		t.Fatal(err)
	}
	request := []byte(`{"jsonrpc":"2.0","id":"discover-1","method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	response, err := server.ServeJSON(t.Context(), request, RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Result struct {
			ResultType   string         `json:"resultType"`
			Versions     []string       `json:"supportedVersions"`
			Capabilities map[string]any `json:"capabilities"`
			Meta         map[string]any `json:"_meta"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Result.ResultType != testResultComplete || !strings.Contains(string(response), `"supportedVersions":["2026-07-28"`) || envelope.Result.Meta[serverInfoMetaKey] == nil {
		t.Fatalf("unexpected discovery result: %s", response)
	}
	if _, ok := envelope.Result.Capabilities["tasks"]; ok {
		t.Fatalf("legacy tasks capability advertised in modern era: %v", envelope.Result.Capabilities)
	}
	if _, ok := envelope.Result.Capabilities["logging"]; ok {
		t.Fatalf("legacy logging capability advertised in modern era: %v", envelope.Result.Capabilities)
	}
	if extensions, ok := envelope.Result.Capabilities["extensions"].(map[string]any); !ok || extensions["example.test/custom"] == nil || extensions["io.modelcontextprotocol/tasks"] != nil {
		t.Fatalf("unexpected modern extensions: %v", extensions)
	}
	listTools := []byte(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	response, err = server.ServeJSON(t.Context(), listTools, RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(response, []byte(`"resultType":"complete"`)) {
		t.Fatalf("modern result lacks resultType: %s", response)
	}
	ping := []byte(`{"jsonrpc":"2.0","id":3,"method":"ping","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	response, err = server.ServeJSON(t.Context(), ping, RequestMeta{})
	if err != nil || !bytes.Contains(response, []byte(`"code":-32601`)) {
		t.Fatalf("modern ping should be unsupported: response=%s err=%v", response, err)
	}
}

func TestUnitModernResultDoesNotMutateHandlerMetadata(t *testing.T) {
	metadata := map[string]any{"custom": "value"}
	result := map[string]any{"resultType": "complete", "_meta": metadata}
	if _, err := modernResult("tools/call", result, map[string]any{"name": "test", "version": "1"}); err != nil {
		t.Fatal(err)
	}
	if _, exists := metadata[serverInfoMetaKey]; exists {
		t.Fatalf("modern result mutated handler metadata: %#v", metadata)
	}
}

func TestUnitModernLogLevelIsPerRequest(t *testing.T) {
	server, err := New(ServerInfo{Name: "modern-server", Version: "1"}, WithMiddleware(func(next Handler) Handler {
		return func(ctx context.Context, request Request) (any, error) {
			if request.Method == testToolsListMethod {
				if err := request.Log(ctx, LogLevelInfo, "below threshold", "test"); err != nil {
					return nil, err
				}
				if err := request.Log(ctx, LogLevelError, "at threshold", "test"); err != nil {
					return nil, err
				}
			}
			return next(ctx, request)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	notifications := make(chan map[string]any, 2)
	meta := RequestMeta{Notify: func(_ context.Context, method string, params any) error {
		values, ok := params.(map[string]any)
		if !ok {
			return errors.New("notification params must be an object")
		}
		notifications <- map[string]any{"method": method, "params": values}
		return nil
	}}
	request := func(id string, logLevel string) {
		t.Helper()
		field := ""
		if logLevel != "" {
			field = `,"io.modelcontextprotocol/logLevel":"` + logLevel + `"`
		}
		payload := `{"jsonrpc":"2.0","id":"` + id + `","method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}` + field + `}}}`
		if _, err := server.ServeJSON(t.Context(), []byte(payload), meta); err != nil {
			t.Fatal(err)
		}
	}
	request("with-level", "warning")
	select {
	case event := <-notifications:
		params, ok := event["params"].(map[string]any)
		if !ok {
			t.Fatalf("notification params are invalid: %v", event)
		}
		if event["method"] != "notifications/message" || params["level"] != LogLevelError {
			t.Fatalf("unexpected log notification: %v", event)
		}
	default:
		t.Fatal("expected error-level log notification")
	}
	request("without-level", "")
	select {
	case event := <-notifications:
		t.Fatalf("log sent without per-request logLevel: %v", event)
	default:
	}
}

func TestUnitModernRequestRequiresMetadata(t *testing.T) {
	server, err := New(ServerInfo{Name: "modern-server", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"server/discover"}`), RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(response, []byte(`"code":-32602`)) {
		t.Fatalf("expected invalid params for missing metadata, got %s", response)
	}
}

func TestUnitInvalidModernNotificationGetsNoResponse(t *testing.T) {
	server, err := New(ServerInfo{Name: "modern-server", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","method":"server/discover"}`), RequestMeta{})
	if err != nil || response != nil {
		t.Fatalf("notification response=%s err=%v", response, err)
	}
}

func TestUnitModernMRTRRejectsInvalidElicitationSchema(t *testing.T) {
	server, err := New(ServerInfo{Name: "modern-server", Version: "1"}, WithMiddleware(func(next Handler) Handler {
		return func(ctx context.Context, request Request) (any, error) {
			if request.Method == testToolsCallMethod {
				return nil, InputRequiredError{InputRequests: map[string]InputRequest{
					"approval": {Method: "elicitation/create", Params: map[string]any{
						"mode": "form", "message": "Approve?", "requestedSchema": map[string]any{"type": "object"},
					}},
				}}
			}
			return next(ctx, request)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"approve","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{"elicitation":{}}}}}`)
	response, err := server.ServeJSON(t.Context(), payload, RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(response, []byte(`"code":-32603`)) || bytes.Contains(response, []byte(`"resultType":"input_required"`)) {
		t.Fatalf("invalid elicitation schema was returned: %s", response)
	}
}

func TestUnitModernMRTRAcceptsSupportedElicitationSchemas(t *testing.T) {
	tests := []struct {
		name   string
		schema string
		valid  bool
	}{
		{name: "primitive properties", schema: `{"type":"object","properties":{"name":{"type":"string"},"age":{"type":"integer"}}}`, valid: true},
		{name: "single select enum", schema: `{"type":"object","properties":{"color":{"type":"string","oneOf":[{"const":"red","title":"Red"},{"const":"blue","title":"Blue"}]}}}`, valid: true},
		{name: "multi select enum", schema: `{"type":"object","properties":{"colors":{"type":"array","items":{"type":"string","enum":["red","blue"]},"minItems":1,"default":["red"]}}}`, valid: true},
		{name: "multi select titled enum", schema: `{"type":"object","properties":{"colors":{"type":"array","items":{"anyOf":[{"const":"red","title":"Red"},{"const":"blue","title":"Blue"}]}}}}`, valid: true},
		{name: "nested object", schema: `{"type":"object","properties":{"profile":{"type":"object","properties":{"name":{"type":"string"}}}}}`, valid: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var schema map[string]any
			if err := json.Unmarshal([]byte(test.schema), &schema); err != nil {
				t.Fatal(err)
			}
			if got := validRequestedSchema(schema); got != test.valid {
				t.Fatalf("validRequestedSchema()=%v, want %v", got, test.valid)
			}
		})
	}
}

func TestUnitPromptWithoutArgumentsOmitsArguments(t *testing.T) {
	server, err := New(ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.RegisterPrompt(Prompt{Name: "greeting", Messages: []PromptMessage{{Role: "user", Text: "Hello"}}}); err != nil {
		t.Fatal(err)
	}
	response, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"prompts/list"}`), RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(response, []byte(`"arguments":null`)) {
		t.Fatalf("prompt with no arguments must omit the field: %s", response)
	}
}

func TestUnitModernURLRequiredErrorUsesMRTR(t *testing.T) {
	server, err := New(ServerInfo{Name: "modern-server", Version: "1"}, WithMiddleware(func(next Handler) Handler {
		return func(ctx context.Context, request Request) (any, error) {
			if request.Method == testToolsCallMethod {
				return nil, URLElicitationRequiredError{Elicitations: []ElicitRequest{{
					ElicitationID: "api-key", URL: "https://example.test/settings", Message: "Add an API key",
				}}}
			}
			return next(ctx, request)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"setup","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{"elicitation":{"url":{}}}}}}`)
	response, err := server.ServeJSON(t.Context(), payload, RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(response, []byte(`"resultType":"input_required"`)) || !bytes.Contains(response, []byte(`"api-key"`)) || bytes.Contains(response, []byte(`"code":-32042`)) {
		t.Fatalf("modern URL elicitation must use MRTR: %s", response)
	}
}

func TestUnitModernListenCancellationDoesNotRespondToCancelledRequest(t *testing.T) {
	server, err := New(ServerInfo{Name: "modern-server", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	notifications := make(chan string, 2)
	meta := RequestMeta{Transport: "stdio", Notify: func(_ context.Context, method string, _ any) error {
		notifications <- method
		return nil
	}}
	listen := []byte(`{"jsonrpc":"2.0","id":"listen-1","method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	response := make(chan []byte, 1)
	go func() {
		value, _ := server.ServeJSON(t.Context(), listen, meta)
		response <- value
	}()
	if method := <-notifications; method != "notifications/subscriptions/acknowledged" {
		t.Fatalf("first notification=%q", method)
	}
	cancelled := []byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"listen-1","_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	if value, err := server.ServeJSON(t.Context(), cancelled, RequestMeta{Transport: "stdio"}); err != nil || value != nil {
		t.Fatalf("cancel notification response=%s err=%v", value, err)
	}
	select {
	case value := <-response:
		if value != nil {
			t.Fatalf("cancelled listen returned a response: %s", value)
		}
	case <-time.After(time.Second):
		t.Fatal("listen did not stop after cancellation")
	}
}

func TestUnitModernListenServerShutdownCompletesWithoutCancellationNotification(t *testing.T) {
	server, err := New(ServerInfo{Name: "modern-server", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	type notification struct {
		method string
		params map[string]any
	}
	notifications := make(chan notification, 2)
	meta := RequestMeta{Transport: "stdio", Notify: func(_ context.Context, method string, params any) error {
		values, ok := params.(map[string]any)
		if !ok {
			return errors.New("notification params must be an object")
		}
		notifications <- notification{method: method, params: values}
		return nil
	}}
	listen := []byte(`{"jsonrpc":"2.0","id":"listen-2","method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	response := make(chan []byte, 1)
	go func() {
		value, _ := server.ServeJSON(ctx, listen, meta)
		response <- value
	}()
	if event := <-notifications; event.method != "notifications/subscriptions/acknowledged" {
		t.Fatalf("first notification=%q", event.method)
	}
	cancel()
	select {
	case value := <-response:
		if !bytes.Contains(value, []byte(`"resultType":"complete"`)) || !bytes.Contains(value, []byte(`"io.modelcontextprotocol/subscriptionId":"listen-2"`)) {
			t.Fatalf("unexpected graceful completion: %s", value)
		}
	case <-time.After(time.Second):
		t.Fatal("listen did not complete after server shutdown")
	}
	select {
	case event := <-notifications:
		t.Fatalf("server sent an unexpected notification after shutdown: %+v", event)
	default:
	}
}

func TestUnitModernCacheableResultsCarryHints(t *testing.T) {
	server, err := New(ServerInfo{Name: "modern-server", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.RegisterResource(Resource{URI: "memo://one", Name: "one", Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	if err := server.RegisterResourceTemplate(ResourceTemplate{
		URITemplate: "memo:///{name}", Name: "person",
		Handler: func(_ context.Context, request ResourceRequest) (Resource, error) {
			return Resource{URI: request.URI, Name: request.Variables["name"], Text: "hello"}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := server.RegisterPrompt(Prompt{Name: "welcome", Messages: []PromptMessage{{Role: "user", Text: "hello"}}}); err != nil {
		t.Fatal(err)
	}
	methods := []struct {
		method string
		params string
	}{
		{method: "server/discover"},
		{method: "tools/list"},
		{method: "prompts/list"},
		{method: "resources/list"},
		{method: "resources/read", params: `,"uri":"memo://one"`},
		{method: "resources/templates/list"},
	}
	for index, item := range methods {
		payload := `{"jsonrpc":"2.0","id":` + string(rune('1'+index)) + `,"method":"` + item.method + `","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}` + item.params + `}}`
		response, err := server.ServeJSON(t.Context(), []byte(payload), RequestMeta{})
		if err != nil {
			t.Fatal(err)
		}
		var envelope struct {
			Result map[string]any `json:"result"`
		}
		if err := json.Unmarshal(response, &envelope); err != nil {
			t.Fatal(err)
		}
		if envelope.Result["resultType"] != testResultComplete || envelope.Result["ttlMs"] != float64(0) || envelope.Result["cacheScope"] != testPrivateCacheScope {
			t.Errorf("%s returned incomplete cache hints: %s", item.method, response)
		}
	}
}

func TestUnitModernMRTRRequiresDeclaredCapabilityShape(t *testing.T) {
	server, err := New(ServerInfo{Name: "modern-server", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterTool(server, "approve", "", func(context.Context, *testInput) (*testOutput, error) {
		return nil, InputRequiredError{InputRequests: map[string]InputRequest{
			"approval": {Method: "elicitation/create", Params: map[string]any{"mode": "form", "message": "Approve?", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}}}},
		}}
	}); err != nil {
		t.Fatal(err)
	}
	request := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"approve","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	response, err := server.ServeJSON(t.Context(), request, RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Error struct {
			Code int `json:"code"`
			Data struct {
				Required map[string]any `json:"requiredCapabilities"`
			} `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Error.Code != -32021 {
		t.Fatalf("expected missing capability error, got %s", response)
	}
	if _, ok := envelope.Error.Data.Required["elicitation"].(map[string]any); !ok {
		t.Fatalf("requiredCapabilities must be a capability object: %s", response)
	}
}

func TestUnitModernResourceReadUsesCurrentErrorAndSupportsBlob(t *testing.T) {
	server, err := New(ServerInfo{Name: "modern-server", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.RegisterResource(Resource{URI: "asset://image", Name: "image", MIMEType: "image/png", Blob: []byte{0, 1, 255}}); err != nil {
		t.Fatal(err)
	}
	request := func(id, uri string) []byte {
		return []byte(`{"jsonrpc":"2.0","id":"` + id + `","method":"resources/read","params":{"uri":"` + uri + `","_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`)
	}
	response, err := server.ServeJSON(t.Context(), request("blob", "asset://image"), RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(response, []byte(`"blob":"AAH/"`)) || bytes.Contains(response, []byte(`"text"`)) {
		t.Fatalf("expected base64 blob content: %s", response)
	}
	response, err = server.ServeJSON(t.Context(), request("missing", "asset://missing"), RequestMeta{})
	if err != nil || !bytes.Contains(response, []byte(`"code":-32602`)) || bytes.Contains(response, []byte(`"code":-32002`)) {
		t.Fatalf("modern resource miss used obsolete error: response=%s err=%v", response, err)
	}
}

func TestUnitModernMultiRoundTripToolCall(t *testing.T) {
	server, err := New(ServerInfo{Name: "modern-server", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	err = RegisterTool(server, "greet", "Greets", func(ctx context.Context, input *testInput) (*testOutput, error) {
		request, _ := RequestFromContext(ctx)
		if len(request.InputResponses) == 0 {
			return nil, InputRequiredError{
				InputRequests: map[string]InputRequest{
					"approval": {
						Method: "elicitation/create",
						Params: map[string]any{
							"mode": "form", "message": "Approve?",
							"requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}},
						},
					},
				},
				RequestState: "opaque-state",
			}
		}
		if request.RequestState != "opaque-state" {
			return nil, errors.New("missing request state")
		}
		return &testOutput{Greeting: "hello " + input.Name}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	meta := `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{"elicitation":{"form":{}}}}`
	initial := []byte(`{"jsonrpc":"2.0","id":"first","method":"tools/call","params":{"name":"greet","arguments":{"name":"Ada"},` + meta + `}}`)
	response, err := server.ServeJSON(t.Context(), initial, RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(response, []byte(`"resultType":"input_required"`)) || !bytes.Contains(response, []byte(`"requestState":"opaque-state"`)) {
		t.Fatalf("unexpected initial result: %s", response)
	}
	retry := []byte(`{"jsonrpc":"2.0","id":"second","method":"tools/call","params":{"name":"greet","arguments":{"name":"Ada"},"inputResponses":{"approval":{"action":"accept","content":{}}},"requestState":"opaque-state",` + meta + `}}`)
	response, err = server.ServeJSON(t.Context(), retry, RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(response, []byte(`"resultType":"complete"`)) || !bytes.Contains(response, []byte(`hello Ada`)) {
		t.Fatalf("unexpected retry result: %s", response)
	}
}

func TestUnitResourceTemplateDecodesSafeVariable(t *testing.T) {
	values, ok := matchTemplate("memo:///{name}", "memo:///Ada%20Lovelace")
	if !ok || values["name"] != "Ada Lovelace" {
		t.Fatalf("values=%v ok=%v", values, ok)
	}
	if _, ok := matchTemplate("memo:///{name}", "memo:///%2F"); ok {
		t.Fatal("accepted escaped path separator")
	}
}

func TestUnitTaskAugmentationAndPolling(t *testing.T) {
	server, err := New(ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterTool(server, "task", "", func(_ context.Context, input *testInput) (*testOutput, error) {
		return &testOutput{Greeting: input.Name}, nil
	}); err != nil {
		t.Fatal(err)
	}
	response, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"task","task":{"ttl":1000},"arguments":{"name":"done"}}}`), RequestMeta{})
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Result struct {
			Task Task `json:"task"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil || envelope.Result.Task.TaskID == "" {
		t.Fatalf("response=%s err=%v", response, err)
	}
	result, err := server.GetTaskResult(t.Context(), envelope.Result.Task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mustJSON(t, result)), "done") {
		t.Fatalf("result=%v", result)
	}
	polled, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":2,"method":"tasks/result","params":{"taskId":"`+envelope.Result.Task.TaskID+`"}}`), RequestMeta{})
	if err != nil || strings.Contains(string(polled), `"error"`) {
		t.Fatalf("polled=%s err=%v", polled, err)
	}
}

func TestUnitTasksAreScopedToTheirSession(t *testing.T) {
	server, err := New(ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterTool(server, "task", "", func(_ context.Context, input *testInput) (*testOutput, error) {
		return &testOutput{Greeting: input.Name}, nil
	}); err != nil {
		t.Fatal(err)
	}
	owner := RequestMeta{SessionID: "owner"}
	response, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"task","task":{"ttl":1000},"arguments":{"name":"private"}}}`), owner)
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Result struct {
			Task Task `json:"task"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil || envelope.Result.Task.TaskID == "" {
		t.Fatalf("response=%s err=%v", response, err)
	}
	if _, err := server.GetTaskResult(t.Context(), envelope.Result.Task.TaskID); err != nil {
		t.Fatal(err)
	}
	other := RequestMeta{SessionID: "other"}
	for _, payload := range []string{
		`{"jsonrpc":"2.0","id":2,"method":"tasks/get","params":{"taskId":"` + envelope.Result.Task.TaskID + `"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tasks/result","params":{"taskId":"` + envelope.Result.Task.TaskID + `"}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tasks/cancel","params":{"taskId":"` + envelope.Result.Task.TaskID + `"}}`,
	} {
		response, err := server.ServeJSON(t.Context(), []byte(payload), other)
		if err != nil || !strings.Contains(string(response), `"code":-32004`) {
			t.Fatalf("payload=%s response=%s err=%v", payload, response, err)
		}
	}
	response, err = server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":5,"method":"tasks/list"}`), other)
	if err != nil || !strings.Contains(string(response), `"tasks":[]`) {
		t.Fatalf("response=%s err=%v", response, err)
	}
}

func TestUnitCancelRequestIsScopedToItsSession(t *testing.T) {
	server, err := New(ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	ownerCtx, ownerCancel := context.WithCancelCause(t.Context())
	key, active := server.trackRequest("owner", json.RawMessage(`"shared"`), ownerCancel)
	defer server.untrackRequest(key, active)
	if err := server.cancelRequest(Request{Meta: RequestMeta{SessionID: "other"}, Params: json.RawMessage(`{"requestId":"shared"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := ownerCtx.Err(); err != nil {
		t.Fatalf("other session cancelled owner request: %v", err)
	}
	if err := server.cancelRequest(Request{Meta: RequestMeta{SessionID: "owner"}, Params: json.RawMessage(`{"requestId":"shared"}`)}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(ownerCtx.Err(), context.Canceled) {
		t.Fatalf("owner request was not cancelled: %v", ownerCtx.Err())
	}
	ownerCancel(context.Canceled)
}

func TestUnitRequestClientFeatureHelpers(t *testing.T) {
	server, err := New(ServerInfo{Name: testServerName, Version: "1"}, WithMiddleware(func(next Handler) Handler {
		return func(ctx context.Context, request Request) (any, error) {
			if request.Method == pingMethod {
				roots, err := request.ListRoots(ctx)
				if err != nil || len(roots.Roots) != 1 {
					return nil, err
				}
			}
			return next(ctx, request)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.ServeJSON(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`), RequestMeta{Call: func(_ context.Context, method string, _ any) (json.RawMessage, error) {
		if method != "roots/list" {
			t.Fatalf("method=%s", method)
		}
		return json.RawMessage(`{"roots":[{"uri":"file:///tmp"}]}`), nil
	}})
	if err != nil || !strings.Contains(string(response), `"result"`) {
		t.Fatalf("response=%s err=%v", response, err)
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

type testTransport func(context.Context, *Server) error

func (transport testTransport) Serve(ctx context.Context, server *Server) error {
	return transport(ctx, server)
}

func TestUnitRunCancelsTransports(t *testing.T) {
	server, _ := New(ServerInfo{Name: testServerName, Version: "1"})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	err := server.RunContext(ctx, testTransport(func(ctx context.Context, _ *Server) error { <-ctx.Done(); return ctx.Err() }))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v", err)
	}
}

func TestUnitRunWaitsForTransportShutdownAfterFailure(t *testing.T) {
	server, _ := New(ServerInfo{Name: testServerName, Version: "1"})
	started := make(chan struct{})
	stopped := make(chan struct{})
	wantErr := errors.New("transport failed")

	err := server.RunContext(t.Context(),
		testTransport(func(ctx context.Context, _ *Server) error {
			close(started)
			<-ctx.Done()
			close(stopped)
			return ctx.Err()
		}),
		testTransport(func(ctx context.Context, _ *Server) error {
			select {
			case <-started:
			case <-ctx.Done():
				return ctx.Err()
			}
			return wantErr
		}),
	)
	if !errors.Is(err, wantErr) {
		t.Fatalf("got %v, want %v", err, wantErr)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("Run returned before the remaining transport stopped")
	}
}
