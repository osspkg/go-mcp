# Agent instructions

## Repository map

- The module root (`go.osspkg.com/mcp`) contains the server, JSON-RPC protocol,
  middleware, and shared types.
- `client/`, `http/`, `sse/`, `stdio/`, and `config/` contain the client,
  transports, and configuration packages. `example/` contains runnable
  examples.
- `README.md` is the project overview; `DOC.md` and `DOC.ru.md` contain the
  detailed English and Russian documentation. `skills/go-mcp/` is the MCP
  authoring skill; keep it aligned when public APIs or examples change.

## Commands

- Run commands from the repository root.
- `make lint` runs `goppy lint` and can update formatted files;
  review its diff afterward.
- `make tests` runs the project test target. `make build` builds for amd64.
- CI uses Go 1.26 and runs `make ci`. The `ci` target includes install,
  license, lint, tests, and build; `install` installs the latest `goppy` and
  runs `goppy setup-lib`.
## Change boundaries

- Typed tool serialization uses the standard library `encoding/json`; preserve
  `json` and `mcp` struct tags when changing models.
- Keep transport behavior aligned across Streamable HTTP, legacy HTTP/SSE, and
  stdio where their protocol contracts overlap. Consult `DOC.md` and
  `DOC.ru.md` for the documented transport behavior.
- MCP middleware wraps JSON-RPC method handling. It does not authorize the
  legacy SSE `GET /sse` handshake; use `sse.Config.AuthorizeSession` to guard
  session creation.
- HTTP and SSE origin checks use exact `AllowedOrigins` entries. Preserve
  duplicate-header rejection and session-allocation checks when changing
  transport request handling.
- Map HTTP authentication/authorization statuses only from the top-level
  JSON-RPC `error.code`; never search serialized response bytes, which may
  contain unrelated nested values.
