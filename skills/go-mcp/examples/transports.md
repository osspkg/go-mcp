# Transport server examples

Use these patterns when a task asks for a minimal server for one transport.
These are concise guidance snippets; use the local API reference for details
about the transport constructors and their contracts.

## Stdio

```go
server, err := mcp.New(mcp.ServerInfo{Name: "stdio-example", Version: "1.0.0"})
if err != nil {
	return err
}
transport := stdio.NewTransport(os.Stdin, os.Stdout)
return server.Run(transport)
```

Only JSON-RPC messages may be written to `os.Stdout`; use `log` (stderr) for
diagnostics.

## Streamable HTTP

```go
transport := mcphttp.NewTransport(mcphttp.Config{
	Address: ":8080",
	Path:    "/mcp",
	AllowedOrigins: []string{"https://client.example"},
})
return server.Run(transport)
```

Modern Streamable HTTP uses stateless `POST /mcp` requests with per-request
metadata headers. Each request returns JSON or a request-scoped SSE stream;
accepted notifications return `202` with no body. Long-lived change events use
`subscriptions/listen`. For 2025-11-25 clients, the same handler retains the
legacy session-bound GET stream and bounded `Last-Event-ID` history, including
server-initiated requests.

## Legacy SSE

```go
transport := sse.NewTransport(sse.Config{
	Address:     ":8080",
	SSEPath:     "/sse",
	MessagePath: "/message",
})
return server.Run(transport)
```

Legacy SSE GET `/sse` does not run MCP middleware. For a protected SSE
endpoint, configure `sse.Config.AuthorizeSession` to authenticate the request
before a session slot is allocated; a nil callback leaves session creation
public. Set `AllowedOrigins` to the exact accepted browser origins. With
`NewTransportWithSSE`, an empty SSE `AllowedOrigins` list inherits the HTTP
transport allow-list.

## One HTTP listener for both protocols

```go
transport := mcphttp.NewTransportWithSSE(
	mcphttp.Config{Address: ":8080", Path: "/mcp"},
	sse.Config{SSEPath: "/sse", MessagePath: "/message"},
)
return server.Run(transport)
```
