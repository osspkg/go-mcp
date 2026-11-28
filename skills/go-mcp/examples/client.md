# MCP client example

The client package supports all transports implemented by this repository:

```go
transport, err := client.NewHTTPTransport("http://127.0.0.1:8080/mcp", client.HTTPConfig{})
if err != nil { return err }
mcpClient, err := client.New(transport)
if err != nil { return err }
defer mcpClient.Close()
if err := mcpClient.Start(ctx); err != nil { return err }
if err := mcpClient.Connect(ctx); err != nil { return err }
tools, err := mcpClient.ListTools(ctx)
if err != nil { return err }
if len(tools.Tools) != 0 {
    _, err = mcpClient.CallTool(ctx, tools.Tools[0].Name, map[string]any{}, nil)
}
return err
```

Use `NewCommandTransport` to launch a child process, `NewStdioTransport` for
already-open streams, or `NewSSETransport` for a legacy `/sse` endpoint.
`StdioConfig.MaxMessageBytes` defaults to 1 MiB and rejects values above the
largest safe Scanner size for the current platform.
`Connect` discovers modern servers and falls back to the legacy initialize
handshake when needed. `OnRequest` handles legacy server-initiated requests;
modern client input uses MRTR and long-lived change events use
`subscriptions/listen`. `OnNotification` handles request-scoped notifications
and legacy list-changed notifications.
