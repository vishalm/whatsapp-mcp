# Contributing

## Local setup

```bash
git clone git@github.com:vishalm/whatsapp-mcp.git
cd whatsapp-mcp
./install.sh        # native, OR
make up             # Docker
```

## Where things live

- `whatsapp-bridge/` — Go. Owns whatsmeow, the HTTP server, SQLite, and
  the admin UI HTML/JS (embedded in `admin.go` as a single string).
- `whatsapp-mcp-server/` — Python. Owns the MCP tool surface. Stateless.
- `scripts/` — One-shot installer helpers.

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the deep tour.

## Running tests / sanity checks

- `make doctor` — diagnostic checks against a running bridge.
- `uv run python -c "import main"` (in `whatsapp-mcp-server/`) — verifies
  the MCP entry point imports cleanly. Will fail loudly if a tool's
  schema is malformed.
- `go build ./...` (in `whatsapp-bridge/`) — verifies the bridge
  compiles.

## Conventions

- **No emoji or icon characters anywhere** — code, docs, SVGs, commits.
  When a visual indicator is needed, inline SVG only.
- **DRY aggressively**. Three similar lines is better than a premature
  abstraction, but six similar lines is a refactor.
- **Idempotent migrations** — `CREATE TABLE IF NOT EXISTS`, `ADD COLUMN`
  best-effort. Boot must be safe on existing databases.
- **No destructive operations at boot** — make `reset` is the explicit
  wipe.
- **Validate webhooks** — HMAC-SHA256 with the per-tenant `app_secret`
  before the body is trusted.
- **Don't commit real secrets** — `.env.example` only.

## Pull requests

- Branch from `main`.
- One change per PR. If two reviewers find themselves arguing about
  unrelated things, the PR was too big.
- Mention which tools / endpoints / tables you touched.
- Update the README if you add or rename a tool.

## Releasing

1. Bump `whatsapp-mcp-server/pyproject.toml` version.
2. Tag: `git tag -a vX.Y.Z -m "vX.Y.Z"`.
3. Push tags: `git push origin --tags`.
