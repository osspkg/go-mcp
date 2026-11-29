# Testing and quality gates

Read this reference before declaring a go-mcp change complete.

## Quality gates

Use the validation commands defined by the target project when the user asks
for code checks or test verification. Before running a check, determine whether
it downloads dependencies, generates code, or rewrites files. Inspect the
worktree before and after mutating checks and preserve unrelated changes.

Add or run tests only when the user explicitly asks for tests or verification.
Otherwise skip test execution and say so. When verification is requested,
choose focused tests for the changed behavior; use race or concurrency checks
when relevant and supported by the target project.

Report a check as incomplete if a required cache, service, or vulnerability
database is unavailable. Do not describe a skipped or incomplete check as
passing.

## Focused coverage

- Core: malformed JSON-RPC, unknown methods, safe errors, registry sealing,
  duplicate names, typed schema and codec behavior.
- Middleware: method/metadata propagation, unauthorized/forbidden mappings,
  and HTTP/SSE status behavior.
- Transports: handshake, content types, body limits, session expiry, client
  disconnects, EOF, cancellation, graceful shutdown, and malformed requests.
- Runtime: all transports start concurrently; cancellation and transport
  failure stop siblings; `Run` waits before returning. Use deterministic
  channels in tests rather than sleeps.

Never assert protocol responses by reading logs from stdout in a stdio test;
stdout is protocol data and diagnostics belong on stderr.
