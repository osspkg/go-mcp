# Middleware and authorization example

Middleware wraps every MCP method, not only `tools/call`. HTTP and SSE copy
request headers into `request.Meta.Headers`.

```go
func requireToken(next mcp.Handler) mcp.Handler {
	return func(ctx context.Context, request mcp.Request) (any, error) {
		if request.Meta.Headers["Authorization"] != "Bearer example-token" {
			return nil, mcp.ErrUnauthorized
		}
		return next(ctx, request)
	}
}

server, err := mcp.New(
	mcp.ServerInfo{Name: "secured", Version: "1.0.0"},
	mcp.WithMiddleware(requireToken),
)
```

Legacy SSE has a GET `/sse` handshake outside the MCP middleware pipeline.
When protecting SSE, set `sse.Config.AuthorizeSession` to perform the equivalent
credential check before session allocation; return `mcp.ErrUnauthorized` or
`mcp.ErrForbidden` for rejected requests. A nil callback keeps the endpoint
public. For the token check above, the corresponding callback can be:

```go
sse.Config{
	AuthorizeSession: func(request *http.Request) error {
		if request.Header.Get("Authorization") != "Bearer example-token" {
			return mcp.ErrUnauthorized
		}
		return nil
	},
}
```

Use `mcp.ErrForbidden` for an authenticated caller without permission. The
core emits safe JSON-RPC errors; HTTP transports also return 401/403 where
applicable. For more detail, see the local [API reference](../references/api_reference.md)
and [transport examples](transports.md).
