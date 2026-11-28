package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.osspkg.com/mcp"
)

type httpHeaderToolInput struct {
	Region string `json:"region" mcp:"header=Region"`
}

func (input *httpHeaderToolInput) UnmarshalJSON(data []byte) error {
	type wire httpHeaderToolInput
	var value wire
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*input = httpHeaderToolInput(value)
	return nil
}

type httpHeaderToolOutput struct{}

func (*httpHeaderToolOutput) MarshalJSON() ([]byte, error) { return []byte(`{}`), nil }

const (
	testServerName             = "test"
	testUnsupportedProtocolEra = "2030-01-01"
)

type flushSignalWriter struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
}

func (writer *flushSignalWriter) Flush() {
	writer.ResponseRecorder.Flush()
	select {
	case writer.flushed <- struct{}{}:
	default:
	}
}

func TestUnitHandlerSessionAndAuthorization(t *testing.T) {
	server, err := mcp.New(mcp.ServerInfo{Name: testServerName, Version: "1"}, mcp.WithMiddleware(func(next mcp.Handler) mcp.Handler {
		return func(ctx context.Context, request mcp.Request) (any, error) {
			if request.Meta.Headers["Authorization"] == "" {
				return nil, mcp.ErrUnauthorized
			}
			return next(ctx, request)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(server, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	modern := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`))
	modern.Header.Set("Content-Type", "application/json")
	modern.Header.Set("MCP-Protocol-Version", "2026-07-28")
	modern.Header.Set("Mcp-Method", "tools/list")
	modernDenied := httptest.NewRecorder()
	handler.ServeHTTP(modernDenied, modern)
	if modernDenied.Code != http.StatusUnauthorized || !strings.Contains(modernDenied.Body.String(), `"code":-32001`) {
		t.Fatalf("modern unauthorized status=%d body=%s", modernDenied.Code, modernDenied.Body.String())
	}
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	denied := httptest.NewRecorder()
	handler.ServeHTTP(denied, request)
	if denied.Code != http.StatusUnauthorized {
		t.Fatalf("got %d", denied.Code)
	}
	request = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer test")
	allowed := httptest.NewRecorder()
	handler.ServeHTTP(allowed, request)
	if allowed.Code != http.StatusOK || allowed.Header().Get("Mcp-Session-Id") == "" {
		t.Fatalf("status=%d headers=%v body=%s", allowed.Code, allowed.Header(), allowed.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(allowed.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	initialized := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	initialized.Header.Set("Content-Type", "application/json")
	initialized.Header.Set("Authorization", "Bearer test")
	initialized.Header.Set("Mcp-Session-Id", allowed.Header().Get("Mcp-Session-Id"))
	initializedResponse := httptest.NewRecorder()
	handler.ServeHTTP(initializedResponse, initialized)
	if initializedResponse.Code != http.StatusAccepted || initializedResponse.Body.Len() != 0 {
		t.Fatalf("status=%d body=%q", initializedResponse.Code, initializedResponse.Body.String())
	}
}

func TestUnitModernHTTPRequiresMatchingMetadataHeaders(t *testing.T) {
	server, err := mcp.New(mcp.ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(server, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	tests := []struct {
		name       string
		version    string
		method     string
		wantStatus int
		wantCode   string
	}{
		{name: "valid", version: "2026-07-28", method: "tools/list", wantStatus: http.StatusOK},
		{name: "missing version", method: "tools/list", wantStatus: http.StatusBadRequest, wantCode: `"code":-32020`},
		{name: "missing method", version: "2026-07-28", wantStatus: http.StatusBadRequest, wantCode: `"code":-32020`},
		{name: "version mismatch", version: "2025-11-25", method: "tools/list", wantStatus: http.StatusBadRequest, wantCode: `"code":-32020`},
		{name: "unsupported mismatched version", version: testUnsupportedProtocolEra, method: "tools/list", wantStatus: http.StatusBadRequest, wantCode: `"code":-32020`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			if test.version != "" {
				request.Header.Set("MCP-Protocol-Version", test.version)
			}
			if test.method != "" {
				request.Header.Set("Mcp-Method", test.method)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			if test.wantCode != "" && !strings.Contains(response.Body.String(), test.wantCode) {
				t.Fatalf("missing error %s in %s", test.wantCode, response.Body.String())
			}
		})
	}
	unsupportedPayload := strings.Replace(payload, `"2026-07-28"`, `"`+testUnsupportedProtocolEra+`"`, 1)
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(unsupportedPayload))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("MCP-Protocol-Version", testUnsupportedProtocolEra)
	request.Header.Set("Mcp-Method", "tools/list")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":-32022`) {
		t.Fatalf("matching unsupported version: status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestUnitModernHTTPRejectsDuplicateStandardHeaders(t *testing.T) {
	server, err := mcp.New(mcp.ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(server, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		payload string
		header  string
		value   string
	}{
		{name: "protocol version", payload: `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`, header: "MCP-Protocol-Version", value: "2026-07-28"},
		{name: "method", payload: `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`, header: "Mcp-Method", value: "tools/list"},
		{name: "name", payload: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"tool","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`, header: "Mcp-Name", value: "tool"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(test.payload))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("MCP-Protocol-Version", "2026-07-28")
			request.Header.Set("Mcp-Method", "tools/list")
			if test.header == "Mcp-Name" {
				request.Header.Set("Mcp-Method", "tools/call")
			}
			request.Header.Set(test.header, test.value)
			request.Header.Add(test.header, test.value)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `"code":-32020`) {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestUnitModernHTTPValidatesToolParameterHeaders(t *testing.T) {
	server, err := mcp.New(mcp.ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	err = mcp.RegisterTool[*httpHeaderToolInput, *httpHeaderToolOutput](server, "header-tool", "", func(context.Context, *httpHeaderToolInput) (*httpHeaderToolOutput, error) {
		return &httpHeaderToolOutput{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(server, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"header-tool","arguments":{"region":"west"},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	tests := []struct {
		name       string
		values     []string
		wantStatus int
		wantCode   string
	}{
		{name: "matching value", values: []string{"west"}, wantStatus: http.StatusOK},
		{name: "missing value", wantStatus: http.StatusBadRequest, wantCode: `"code":-32020`},
		{name: "mismatched value", values: []string{"east"}, wantStatus: http.StatusBadRequest, wantCode: `"code":-32020`},
		{name: "duplicate value", values: []string{"west", "west"}, wantStatus: http.StatusBadRequest, wantCode: `"code":-32020`},
		{name: "encoded value", values: []string{"=?base64?d2VzdA==?="}, wantStatus: http.StatusOK},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("MCP-Protocol-Version", "2026-07-28")
			request.Header.Set("Mcp-Method", "tools/call")
			request.Header.Set("Mcp-Name", "header-tool")
			for _, value := range test.values {
				request.Header.Add("Mcp-Param-Region", value)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			if test.wantCode != "" && !strings.Contains(response.Body.String(), test.wantCode) {
				t.Fatalf("missing error %s in %s", test.wantCode, response.Body.String())
			}
		})
	}
}

func TestUnitModernHTTPNotificationReturnsAcceptedWithoutBody(t *testing.T) {
	server, err := mcp.New(mcp.ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(server, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("MCP-Protocol-Version", "2026-07-28")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || response.Body.Len() != 0 {
		t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
	}
}

func TestUnitDecodeMcpNameHeaderRejectsUnsafePlainValues(t *testing.T) {
	tests := []struct {
		name   string
		value  string
		want   string
		wantOK bool
	}{
		{name: "plain value", value: "get_weather", want: "get_weather", wantOK: true},
		{name: "partial sentinel prefix is plain", value: "=?base64?literal", want: "=?base64?literal", wantOK: true},
		{name: "non ascii must be encoded", value: "météo"},
		{name: "edge whitespace must be encoded", value: " weather "},
		{name: "control character must be encoded", value: "weather\ttool"},
		{name: "invalid sentinel encoding", value: "=?base64?not-base64?="},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := decodeHeaderValue(test.value)
			if got != test.want || ok != test.wantOK {
				t.Fatalf("decodeHeaderValue(%q)=(%q,%v), want (%q,%v)", test.value, got, ok, test.want, test.wantOK)
			}
		})
	}
}

func TestUnitModernHTTPHandlerCloseCompletesSubscription(t *testing.T) {
	server, err := mcp.New(mcp.ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(server, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	body := `{"jsonrpc":"2.0","id":"listen-1","method":"subscriptions/listen","params":{"notifications":{"toolsListChanged":true},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("MCP-Protocol-Version", "2026-07-28")
	request.Header.Set("Mcp-Method", "subscriptions/listen")
	response := &flushSignalWriter{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{}, 2)}
	done := make(chan struct{})
	go func() {
		handler.ServeHTTP(response, request)
		close(done)
	}()
	select {
	case <-response.flushed:
	case <-time.After(time.Second):
		t.Fatal("subscription acknowledgment was not flushed")
	}
	handler.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("subscription did not stop when the handler closed")
	}
	bodyText := response.Body.String()
	ackIndex := strings.Index(bodyText, "notifications/subscriptions/acknowledged")
	cancelledIndex := strings.Index(bodyText, "notifications/cancelled")
	finalIndex := strings.Index(bodyText, `"id":"listen-1"`)
	if ackIndex < 0 || cancelledIndex >= 0 || finalIndex <= ackIndex || !strings.Contains(bodyText, `"resultType":"complete"`) {
		t.Fatalf("expected acknowledgment then graceful completion, got %s", bodyText)
	}
}

func TestUnitServerAcceptsNilContext(t *testing.T) {
	server := Server(nil, ServerConfig{})
	if server == nil {
		t.Fatal("nil server")
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestUnitRejectsInvalidOrigin(t *testing.T) {
	server, err := mcp.New(mcp.ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(server, Config{AllowedOrigins: []string{"https://allowed.example"}})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "https://evil.example")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("got status %d", response.Code)
	}
}

func TestUnitStreamableHTTPGetResumesNotifications(t *testing.T) {
	server, err := mcp.New(mcp.ServerInfo{Name: testServerName, Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.RegisterResource(mcp.Resource{URI: "memo://one", Name: "one"}); err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(server, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	initRequest := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	initRequest.Header.Set("Content-Type", "application/json")
	initResponse := httptest.NewRecorder()
	handler.ServeHTTP(initResponse, initRequest)
	sessionID := initResponse.Header().Get("Mcp-Session-Id")
	if sessionID == "" {
		t.Fatal("missing session id")
	}
	subscribe := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"resources/subscribe","params":{"uri":"memo://one"}}`))
	subscribe.Header.Set("Content-Type", "application/json")
	subscribe.Header.Set("Mcp-Session-Id", sessionID)
	handler.ServeHTTP(httptest.NewRecorder(), subscribe)
	if err := server.NotifyResourceUpdated(t.Context(), "", "memo://one"); err != nil {
		t.Fatal(err)
	}
	get := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	get.Header.Set("Mcp-Session-Id", sessionID)
	stream := httptest.NewRecorder()
	handler.ServeHTTP(stream, get)
	if stream.Code != http.StatusOK || !strings.Contains(stream.Body.String(), "notifications/resources/updated") || !strings.Contains(stream.Body.String(), "id: "+sessionID+":") {
		t.Fatalf("status=%d body=%s", stream.Code, stream.Body.String())
	}
	lastID := strings.Split(strings.Split(stream.Body.String(), "id: ")[1], "\n")[0]
	resumed := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	resumed.Header.Set("Mcp-Session-Id", sessionID)
	resumed.Header.Set("Last-Event-ID", lastID)
	resumedContext, cancel := context.WithTimeout(resumed.Context(), 10*time.Millisecond)
	defer cancel()
	resumed = resumed.WithContext(resumedContext)
	finished := make(chan struct{})
	go func() {
		handler.ServeHTTP(httptest.NewRecorder(), resumed)
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("resumed GET did not stop on context cancellation")
	}
}

func TestUnitStreamableHTTPCorrelatesServerRequest(t *testing.T) {
	server, err := mcp.New(mcp.ServerInfo{Name: testServerName, Version: "1"}, mcp.WithMiddleware(func(next mcp.Handler) mcp.Handler {
		return func(ctx context.Context, request mcp.Request) (any, error) {
			if request.Method == "ping" {
				result, err := request.CallClient(ctx, "roots/list", map[string]any{})
				if err != nil {
					return nil, err
				}
				return result, nil
			}
			return next(ctx, request)
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	handler, err := NewHandler(server, DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	initRequest := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	initRequest.Header.Set("Content-Type", "application/json")
	initResponse := httptest.NewRecorder()
	handler.ServeHTTP(initResponse, initRequest)
	sessionID := initResponse.Header().Get("Mcp-Session-Id")
	if sessionID == "" {
		t.Fatal("missing session id")
	}
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		ping := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`))
		ping.Header.Set("Content-Type", "application/json")
		ping.Header.Set("Mcp-Session-Id", sessionID)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, ping)
		result <- response
	}()
	stream := httptest.NewRecorder()
	get := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	get.Header.Set("Mcp-Session-Id", sessionID)
	handler.ServeHTTP(stream, get)
	data := strings.Split(stream.Body.String(), "data: ")
	if len(data) < 2 {
		t.Fatalf("stream=%s", stream.Body.String())
	}
	line := strings.TrimSpace(strings.Split(data[1], "\n")[0])
	var request struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(line), &request); err != nil || request.ID == "" {
		t.Fatalf("request=%s err=%v", line, err)
	}
	response := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":"`+request.ID+`","result":{"roots":[]}}`))
	response.Header.Set("Content-Type", "application/json")
	response.Header.Set("Mcp-Session-Id", sessionID)
	handler.ServeHTTP(httptest.NewRecorder(), response)
	select {
	case pingResponse := <-result:
		if pingResponse.Code != http.StatusOK || !strings.Contains(pingResponse.Body.String(), `"roots"`) {
			t.Fatalf("ping=%d %s", pingResponse.Code, pingResponse.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("server request was not completed")
	}
}
