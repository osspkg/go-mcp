# go-mcp examples

Each directory contains a standalone `main.go` and runs without external
dependencies:

```bash
go run ./example/stdio
go run ./example/http
go run ./example/sse
go run ./example/middleware
go run ./example/config-env
go run ./example/config-yaml -- example/config-yaml/server.yaml
go run ./example/features
go run ./example/tasks
go run ./example/discovery
MCP_ENDPOINT=http://127.0.0.1:8080/mcp go run ./example/client
# Or launch a local stdio server as a child process:
go run ./example/client -- ./path/to/mcp-server --flag
```

## Examples

- `stdio` — newline-delimited JSON-RPC over stdin/stdout.
- `http` — stateless MCP 2026-07-28 on `POST /mcp`, with 2025-11-25 session and GET compatibility.
- `sse` — legacy SSE on `/sse` and `/message`.
- `middleware` — `Authorization` header validation.
- `config-env` — configuration from `MCP_*` environment variables.
- `config-yaml` — configuration from a flat YAML file.
- `features` — modern metadata, tool annotations, icons, output schema, progress, and logging; roots/sampling/elicitation are legacy-only.
- `tasks` — legacy task-augmented tool execution with cancellation and polling.
- `discovery` — OAuth protected-resource and authorization-server metadata.
- `client` — modern discovery with legacy fallback, tool discovery, invocation,
  and optional child-process stdio launch.

All MCP servers run through `server.Run(transports...)`. The library
automatically handles shutdown on `os.Interrupt` or `SIGTERM`. The standalone
`discovery` example serves only OAuth/OIDC metadata with `net/http`.

Modern HTTP carries request-scoped notifications on each POST response and
long-lived change events over `subscriptions/listen`; it does not send
standalone server-initiated requests. The 2025-11-25 compatibility path retains
its session stream and server-initiated requests. See [DOC.md](../DOC.md) for
MRTR, legacy Tasks, OAuth/OIDC discovery metadata, and tool annotations.

For example, enable HTTP instead of stdio for the environment configuration
example:

```bash
MCP_ENABLE_STDIO=false MCP_ENABLE_HTTP=true go run ./example/config-env
```
