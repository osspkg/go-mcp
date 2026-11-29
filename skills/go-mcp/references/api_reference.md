# go-mcp API reference

Use this reference when implementing protocol behavior or choosing public
APIs. The module path is `go.osspkg.com/mcp`; the modern MCP revision is
`2026-07-28`, with compatibility for legacy `2025-11-25` clients.

## Package boundaries

| Package | Responsibility |
| --- | --- |
| `mcp` | Server identity, registry, JSON-RPC dispatch, tools, resources, prompts, middleware, runtime composition |
| `mcp/stdio` | Newline-delimited JSON-RPC over `io.Reader`/`io.Writer` |
| `mcp/http` | Streamable HTTP handler and transport at `/mcp` by default |
| `mcp/sse` | Legacy HTTP+SSE transport at `/sse` and `/message` by default |
| `mcp/config` | Flat env/YAML configuration and transport assembly |
| `mcp/client` | Client core plus stdio, Streamable HTTP, and SSE transports |

The root package must not import transport packages. Runtime serialization and
other runtime behavior use the Go standard library.

## Server construction and registration

```go
server, err := mcp.New(mcp.ServerInfo{
	Name:         "greetings",
	Version:      "1.0.0",
	Instructions: "Use the greet tool for short greetings.",
})
```

`ServerInfo` may also include a title, description, website URL, and icon
descriptors. `WithCapabilities` adds application-specific capability fields.
The runtime derives modern catalog capabilities and legacy logging/Tasks
capabilities from registered features.

Use it for experimental or vendor-defined capabilities, or to override a
top-level standard capability:

```go
mcp.WithCapabilities(map[string]any{
	"experimental": map[string]any{"vendor.example": map[string]any{"enabled": true}},
})
```

The map is copied at construction. Modern servers advertise capabilities from
`server/discover`; legacy servers advertise them from `initialize`.

Register every catalog item before starting a transport. The first request
seals the registry, after which registration returns `mcp.ErrStarted`.
Duplicate tool, resource, template, and prompt names are rejected.

```go
err := mcp.RegisterTool(server, "greet", "Returns a greeting", handler)
err = server.RegisterResource(mcp.Resource{URI: "memo://welcome", Name: "welcome", Text: "hello"})
err = server.RegisterResourceTemplate(mcp.ResourceTemplate{
	URITemplate: "memo://people/{name}", Name: "person",
	Handler: func(ctx context.Context, request mcp.ResourceRequest) (mcp.Resource, error) {
		return mcp.Resource{URI: request.URI, Name: request.Variables["name"], Text: "hello"}, nil
	},
})
err = server.RegisterPrompt(mcp.Prompt{
	Name: "welcome", Messages: []mcp.PromptMessage{{Role: "user", Text: "hello"}},
})
```

Check each registration error; do not ignore duplicate or validation failures.

## Typed tools and schema

`RegisterTool` infers `In` and `Out` from the handler. `In` must be a pointer to
a struct so its input schema can be derived. `encoding/json` serializes values
using their struct tags and honors any custom JSON methods:

```go
type Input struct {
	Name string `json:"name" mcp:"description=Person name"`
}

type Output struct {
	Greeting string `json:"greeting"`
}

err := mcp.RegisterTool(server, "greet", "Returns a greeting",
	func(ctx context.Context, input *Input) (*Output, error) {
		return &Output{Greeting: "Hello, " + input.Name}, nil
	})
```

Schema rules are intentionally small and deterministic:

- the JSON tag name is the wire property name; an empty name falls back to the
  Go field name;
- `json:"-"` omits a field;
- fields without `omitempty` are in `required`;
- `mcp:"description=..."` adds a property description;
- `mcp:"header=Region"` marks a string, integer, or boolean input for modern HTTP `Mcp-Param-Region` mirroring and server-side validation;
- scalar, pointer, struct, slice, and array shapes are supported by the local
  schema generator; unsupported shapes fail at registration;
- tool results become both `structuredContent` and JSON text content.

## Middleware and errors

Middleware runs around every JSON-RPC MCP request. The request includes the method,
raw params, transport name, session ID, and copied HTTP headers where the
transport has headers.

```go
func requireToken(next mcp.Handler) mcp.Handler {
	return func(ctx context.Context, request mcp.Request) (any, error) {
		if request.Meta.Headers["Authorization"] != "Bearer example-token" {
			return nil, mcp.ErrUnauthorized
		}
		return next(ctx, request)
	}
}

server, err := mcp.New(info, mcp.WithMiddleware(requireToken))
```

Return `mcp.ErrUnauthorized` or `mcp.ErrForbidden` for auth decisions. The
JSON-RPC response uses safe messages/codes; HTTP transports additionally use
401/403 where the request path can express an HTTP status.

## Transport authorization and legacy sessions

MCP middleware runs for JSON-RPC requests, not every HTTP endpoint. Legacy
SSE GET `/sse` is a transport handshake that allocates a session before a
JSON-RPC request reaches middleware. For a protected server, configure
`sse.Config.AuthorizeSession` to apply the same authentication or authorization
decision before allocation. Return `mcp.ErrUnauthorized` or `mcp.ErrForbidden`
for expected denials. A nil callback intentionally leaves legacy SSE session
creation public.

The Streamable HTTP legacy path should allocate `Mcp-Session-Id` only after a
valid JSON-RPC 2.0 `initialize` request with an ID receives a successful
`result`. Malformed requests, notifications, and middleware rejections must not
allocate a session. For HTTP status mapping, parse only the top-level JSON-RPC
`error.code`; never search serialized response bytes, because successful
`structuredContent` may contain a nested code with the same value.

`AllowedOrigins` is an exact allow-list for non-empty Origin headers. In the
combined HTTP/SSE transport, an empty SSE allow-list inherits HTTP
`AllowedOrigins`. Origin checks are not a substitute for the SSE authorization
callback.

## Protocol surface

The modern dispatcher implements `server/discover`, `tools/list`, `tools/call`,
`resources/list`, `resources/templates/list`, `resources/read`, `prompts/list`,
`prompts/get`, `subscriptions/listen`, and MRTR. The legacy dispatcher also
supports `initialize`, `ping`, logging, resource subscriptions, and Tasks.
Modern successful results include `resultType`; cacheable results also include
`ttlMs` and `cacheScope`. Malformed JSON-RPC, invalid params, unknown methods,
and missing catalog entries produce safe errors.

The core also exposes `RequestFromContext` for typed handlers. Modern
`Request.SendNotification` supports request-scoped progress and log messages;
client input is represented by `InputRequiredError` and returned through MRTR.
Legacy request `Call` callbacks support server-initiated sampling, roots, and
elicitation. Use `RegisterToolWithOptions` for tool annotations, icons,
`outputSchema`, and legacy task support.

## Client API

`go.osspkg.com/mcp/client` provides `Client`, `Transport`, and constructors
`NewCommandTransport`, `NewStdioTransport`, `NewHTTPTransport`, and
`NewSSETransport`. `NewCommandTransport` starts a child process lazily and
terminates it with the client context; command creation and startup failures
are returned by `Client.Start`. Call `Start` with a lifecycle context, then
`Connect`; catalog helpers expose tools, resources, and prompts. `Connect` uses
modern discovery and falls back to the legacy `Initialize` handshake when the
server is older. Use explicit `Initialize` only when selecting the legacy era.
`CallToolWithInputs`, `ReadResourceWithInputs`, and `GetPromptWithInputs` retry
MRTR requests; `Listen` opens modern subscriptions. Legacy Task helpers and
`OnRequest` handlers for `roots/list`, `sampling/createMessage`, or
`elicitation/create` remain available. `OnNotification` handles request-scoped
notifications and legacy list-changed notifications.
The package has no authentication or TLS policy and uses only the standard
library.

For transport details, consult the official
[MCP 2026-07-28 specification](https://modelcontextprotocol.io/specification/2026-07-28/basic/index),
the [legacy 2025-11-25 transport specification](https://modelcontextprotocol.io/specification/2025-11-25/basic/transports),
and the repository's [lifecycle reference](lifecycle.md).
