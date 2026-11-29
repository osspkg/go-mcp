---
name: go-mcp
description: Build, extend, test, and document MCP servers with go.osspkg.com/mcp across stdio, Streamable HTTP, and legacy SSE.
metadata:
  short-description: Work with the go-mcp server library
---

# go-mcp

Use this skill when a task builds or maintains an MCP server with this
repository's `go.osspkg.com/mcp` module. Do not apply it to generic Go work or
to a different MCP implementation unless the user explicitly asks for a
porting comparison.

## Non-negotiable constraints

- Model serialization and all other runtime code use the Go standard library.
  Do not add YAML, HTTP, JSON-RPC, logging, or signal dependencies; the
  repository implements those boundaries with the standard library.
- Target MCP revision is `2026-07-28` for modern requests and preserve
  `2025-11-25` as the initialize-based legacy era. Modern Streamable HTTP is
  stateless POST; SSE and the 2025 session-based HTTP flow are compatibility
  paths; stdio is newline-delimited JSON-RPC.
- Keep the core package transport-independent. Transport packages may import
  `mcp`, but `mcp` must not import `mcp/stdio`, `mcp/http`, or `mcp/sse`.
- Register tools, resources, templates, and prompts before the first request.
  The first `ServeJSON` call seals the registry; duplicate names and late
  registration must return errors rather than mutate live state.
- Preserve request contexts through middleware, typed tool handlers, dynamic
  resources, prompts, and transport shutdown. Never write diagnostics to the
  stdio protocol writer.
- Public identifiers need accurate godoc. Keep examples buildable with the
  target project's Go test suite and avoid examples that require network
  services or secrets.

## Runtime and API decisions

- `server.Run(transports...)` owns the normal process lifecycle. It creates a
  signal context for `os.Interrupt` and `syscall.SIGTERM`, starts transports
  concurrently, cancels siblings after a transport error, waits for all
  transports, and returns `context.Canceled` for signal-triggered shutdown.
- `server.RunContext(ctx, transports...)` is the escape hatch for an embedding
  application or a test that owns cancellation. Do not reintroduce signal
  setup in every example when `Run` is appropriate.
- Build transports with `stdio.NewTransport`, `http.NewTransport`,
  `http.NewTransportWithSSE`, or `sse.NewTransport`. Use `config.Transports`
  when configuration selects transports; HTTP and SSE share one listener when
  both are enabled through that adapter.
- Use `go.osspkg.com/mcp/client` when an application must consume a server:
  start `client.NewHTTPTransport`, `client.NewCommandTransport`,
  `client.NewStdioTransport`, or `client.NewSSETransport`, then call `Connect`
  before using the catalog. Connect discovers modern servers and falls back to
  the legacy `Initialize` handshake. Modern client input uses MRTR results and
  `subscriptions/listen`; Task helpers and `OnRequest` handlers for server-
  initiated roots, sampling, or elicitation apply to the legacy protocol era.
- Modern successful results require `resultType`; cacheable results require
  `ttlMs` and `cacheScope`. HTTP requests mirror protocol version and method
  metadata into required headers, and accepted notifications return 202 with
  no body.
- Typed tools use `RegisterTool[In, Out]` inference. `In` must be a pointer to
  a struct; `encoding/json` handles input and output using standard `json`
  tags and honors custom JSON methods. `omitempty` makes a field optional;
  `mcp:"description=..."` populates schema descriptions, and
  `mcp:"header=..."` opts a primitive tool input into modern HTTP header
  mirroring and validation.
- Middleware wraps every JSON-RPC MCP method, including `initialize` and
  listings. HTTP/SSE headers are available in `request.Meta.Headers`. It does
  not cover transport-only endpoints: legacy SSE GET `/sse` allocates a session
  before JSON-RPC and does not invoke MCP middleware. For protected SSE,
  configure `sse.Config.AuthorizeSession` to apply the same authorization
  decision before allocation; a nil callback leaves session creation public.
  `AllowedOrigins` is an exact allow-list for non-empty Origin values; duplicate
  Origin values are rejected. In `NewTransportWithSSE`, an empty legacy
  `AllowedOrigins` list inherits the HTTP list. Map auth failures to
  `mcp.ErrUnauthorized` or `mcp.ErrForbidden`. When deriving HTTP status from a
  legacy JSON-RPC response, inspect only top-level `error.code`; raw byte
  searches can confuse nested `structuredContent` with an RPC error.
- Configuration callers choose exactly one loader: `config.LoadEnv()` for
  `MCP_*` variables or `config.LoadYAML(path)` for the supported flat scalar
  YAML subset. Do not merge the returned values.

## Task workflow

1. Start with the relevant reference or example listed in Supporting material.
   Verify API details against the task's current source before changing
   behavior, and preserve unrelated worktree changes.
2. Keep transport-independent logic in the core and transport details in the
   appropriate subpackage. Consult the local lifecycle, configuration, and
   API references before making decisions in those areas.
3. Add or update focused tests when the user explicitly requests tests or
   verification. Otherwise, do not add or run tests; report that they were
   not run.
4. Keep relevant skill-local examples and references aligned with the guidance
   in this skill. Keep protocol output and diagnostics on their documented
   streams.
5. Use the [Testing reference](references/testing.md) for validation guidance.
   Inspect changes before and after any mutating check, preserve unrelated
   work, and report checks run, skipped, or blocked with their limitations.

## Supporting material

Read only the references relevant to the current task:

- [API reference](references/api_reference.md) for package boundaries,
  registration, typed tools, middleware, and protocol behavior.
- [Lifecycle reference](references/lifecycle.md) for `Run`, `RunContext`,
  signal handling, and transport shutdown.
- [Configuration reference](references/configuration.md) for env/YAML keys,
  defaults, validation, and transport assembly.
- [Testing reference](references/testing.md) for project quality gates and
  focused test expectations.
- [Transport examples](examples/transports.md),
- [Client examples](examples/client.md),
  [middleware example](examples/middleware.md),
  [catalog example](examples/catalog.md), and
  [configuration examples](examples/configuration.md) when writing or
  reviewing sample servers.

The examples in this skill are concise guidance snippets, not necessarily
standalone programs. Verify API details against the implementation context
when expanding them.
