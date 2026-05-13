# WhatsApp MCP

> An MCP (Model Context Protocol) server that gives any AI assistant — Claude,
> Cursor, you name it — the power to read your WhatsApp messages **and place
> Cloud API voice calls**. Multi-tenant. Prepaid wallet. Local or hosted.
> One command to run.

```
docker compose --profile tunnel up
```

That's it. Open `http://localhost:8080/admin`, follow the 5-step wizard,
and you're live.

### Deploy to your own cloud

| Platform | One-line |
|---|---|
| **Fly.io** | `fly launch --copy-config --name whatsapp-mcp && fly volumes create whatsapp_store --size 1 && fly deploy` |
| **Railway** | `railway up` (after `railway link`) |
| **Render** | Push to GitHub, click **New + > Blueprint**, select this repo |
| **Docker (any host)** | `docker run -p 8080:8080 -v whatsapp_store:/home/app/store ghcr.io/vishalm/whatsapp-mcp-bridge:latest` |

---

## What this gives you

```mermaid
flowchart LR
    subgraph User["You / your AI"]
      Claude[Claude Desktop / Cursor]
    end

    subgraph MCP["whatsapp-mcp-server (Python, stdio)"]
      direction TB
      msg[12 messaging tools]
      call[16 calling tools]
    end

    subgraph Bridge["whatsapp-bridge (Go, port 8080)"]
      direction TB
      wm[whatsmeow client]
      admin["/admin config UI"]
      api[REST + webhook]
      db[("SQLite messages.db")]
    end

    subgraph Cloud["WhatsApp Business Cloud API"]
      graph[Graph API]
      hooks[Webhooks]
    end

    Claude <-- stdio --> MCP
    MCP <-- HTTP --> Bridge
    Bridge <-- WebSocket --> WAPersonal[(Personal WhatsApp)]
    Bridge <-- HTTPS --> graph
    hooks --> Bridge
    Bridge --- db
```

| Surface                       | What it does                                                                                  |
|-------------------------------|-----------------------------------------------------------------------------------------------|
| **Personal WhatsApp**         | Search and read messages, send text + media, download attachments. Linked via QR (whatsmeow). |
| **WhatsApp Business Calling** | Initiate / accept / reject / terminate voice calls, manage call permissions, view history.    |
| **Multi-tenant**              | Add as many WhatsApp Business phone numbers as you want. Each gets its own webhook URL.       |
| **Admin UI**                  | Browser-based tenant config, live health checks, doctor diagnostics, QR scanner, MCP wiring.  |

---

## Quickstart (60 seconds)

### Option A — Docker (recommended)

```bash
git clone git@github.com:vishalm/whatsapp-mcp.git
cd whatsapp-mcp
make tunnel        # starts bridge + Cloudflare quick tunnel
```

Open **http://localhost:8080/admin** (default credentials `admin / changeme`),
then follow the in-browser wizard.

### Option B — Native (no Docker)

```bash
git clone git@github.com:vishalm/whatsapp-mcp.git
cd whatsapp-mcp
./install.sh       # auto-installs Go + uv + ffmpeg if missing
cd whatsapp-bridge && ./whatsapp-bridge
```

Open **http://localhost:8080/admin**.

### Wire up Claude Desktop

```bash
make mcp           # or: python3 scripts/install_mcp.py --repo-root "$(pwd)" --client claude
```

Restart Claude Desktop. You'll see `whatsapp` in the MCP servers list with
**28 tools** ready to use.

---

## How a call gets placed (end-to-end)

```mermaid
sequenceDiagram
    autonumber
    participant LLM as Claude / Cursor
    participant MCP as whatsapp-mcp-server
    participant Bridge as whatsapp-bridge
    participant Graph as Graph API
    participant User as Customer phone

    LLM->>MCP: initiate_call_smart(to=14155551234)
    MCP->>Bridge: GET /api/tenants/default
    Bridge-->>MCP: tenant config (token, phone_number_id)
    MCP->>Graph: GET /call_permissions?user_wa_id=...
    Graph-->>MCP: { status: "no_permission" }
    MCP->>Graph: POST /messages (call_permission_request)
    Graph-->>User: "Allow Business to call you?"
    User-->>Graph: ACCEPT
    Graph-->>Bridge: webhook /webhook/default (call_permission_update)
    Bridge->>Bridge: persist permission to SQLite
    LLM->>MCP: initiate_call(to=14155551234)
    MCP->>Graph: POST /{phone_number_id}/calls (action=connect)
    Graph-->>Bridge: webhook (call_connect with SDP offer)
    Bridge->>Bridge: persist call + event
    Note over LLM: LLM can list_calls / get_call_events later
```

---

## The first-run wizard

The admin UI walks you through every Cloud API field with deep links to the
exact Meta pages.

```mermaid
flowchart TB
    s1["1. Sign in to Meta for Developers"] --> s2
    s2["2. Paste Access Token →<br/>auto-detect App ID"] --> s3
    s3["3. Paste Phone Number ID + WABA ID"] --> s4
    s4["4. Test connection<br/>(Graph API ping)"] --> s5
    s5{"connected?"}
    s5 -- yes --> s6["5. Subscribe webhook<br/>(bridge does it for you)"]
    s5 -- no  --> s2
    s6 --> s7["6. Send test call /<br/>permission request"]
    s7 --> done["Done — LLM can now call"]
```

Friction-killers built in:

- **Probe & auto-fill App ID** — paste your access token, click probe, the wizard hits `/debug_token` and fills the App ID field.
- **Auto-generated webhook verify token** — leave blank, we generate a random hex string and use it for both sides of the handshake.
- **One-click webhook subscription** — wizard calls `POST /{app_id}/subscriptions` on the Meta App for you. You never visit Meta's webhook tab.
- **Auto-prefilled callback URL** — if a Cloudflare quick-tunnel is running, the wizard reads its URL and prefills the field.
- **Browser QR code** — link personal WhatsApp from any browser (handy when the bridge runs in Docker — no terminal access needed).
- **Live doctor card** — every diagnostic check on one screen with a fix hint per finding.

---

## Architecture (deeper view)

```mermaid
flowchart TB
    subgraph Host["Your machine"]
      claude[Claude Desktop / Cursor]
      mcp[Python MCP server<br/>stdio launched by Claude]
      bridge[Go bridge<br/>:8080]
      sqlite[(messages.db)]
      cf[cloudflared sidecar<br/>optional]
    end

    subgraph Phone["Your WhatsApp phone"]
      wa[Personal WhatsApp account]
    end

    subgraph Meta["WhatsApp Business Cloud API"]
      g["Graph API<br/>graph.facebook.com"]
      hooks[Webhook delivery]
    end

    claude <-->|stdio MCP| mcp
    mcp -->|HTTP| bridge
    bridge -->|WebSocket| wa
    bridge -->|HTTPS Bearer token| g
    hooks -->|HTTPS POST with HMAC| cf
    cf --> bridge
    bridge <--> sqlite
```

### Why split Go + Python?

- **Go** owns the long-running stuff: whatsmeow's WebSocket, HTTP server, SQLite, HMAC signature verification on incoming webhooks. CGO is needed for go-sqlite3 anyway.
- **Python** owns the MCP layer: it's stdio-spawned by Claude per session, so it needs zero state. It reads tenant config from the bridge at call-time, so admin edits take effect instantly.

### Data flow

| Path | Travels through |
|---|---|
| Outbound messages (personal WA) | MCP → bridge → whatsmeow → WhatsApp servers |
| Outbound calls (Business) | MCP → Graph API directly (config fetched from bridge) |
| Inbound messages | WhatsApp → whatsmeow → bridge SQLite |
| Inbound call webhooks | Meta → tunnel → bridge `/webhook/{tenant_slug}` → SQLite |
| MCP tool reads (history) | MCP → bridge `/api/calls` → SQLite |

---

## Prepaid wallet — billing made boring

Each tenant has **one balance**, in dollars. Every metered event debits it:

```mermaid
flowchart LR
    msg[Send message] --> debit[Debit wallet]
    call[Call minute] --> debit
    ai[AI agent minute] --> debit
    debit --> ledger[(usage_ledger)]
    ledger --> dash[Admin: balance + breakdown]
    topup[Top up bundle] -.-> wallet[(wallets)]
    debit --> wallet
```

Default rate card (editable in `/admin/api/rate-card`):

| Service | Unit | Default cost |
|---|---|---|
| `whatsapp_text_message` | per message | $0.005 |
| `whatsapp_call_minute` | per minute  | $0.03 |
| `openai_realtime_minute` | per minute | $0.12 |
| `platform_fee_percent` | multiplier | 10% on all of the above |

Top-up bundles, surfaced as the only thing the user sees:

| Bundle | What it buys (default rate) |
|---|---|
| **$10**  | ~1,800 messages, or ~300 call minutes, or ~75 AI minutes |
| **$25**  | ~4,500 messages, or ~755 call minutes, or ~189 AI minutes |
| **$100** | ~18,000 messages, or ~3,030 call minutes, or ~757 AI minutes |

Real payments (Stripe / Razorpay) drop in behind the same `TopUpWallet`
function — for now top-ups are recorded as manual credits via the admin
panel or the `top_up_wallet` MCP tool. See [docs/BILLING.md](docs/BILLING.md).

---

## AI voice agent (OpenAI Realtime)

```mermaid
sequenceDiagram
    participant Phone as Customer
    participant Meta
    participant Bridge
    participant MCP
    participant Media as Media gateway
    participant OAI as OpenAI Realtime

    Phone->>Meta: places WhatsApp call
    Meta->>Bridge: webhook call_connect (SDP)
    MCP->>MCP: answer_with_ai_agent(call_id, system_prompt)
    MCP->>Media: start AI session
    Media->>OAI: WebSocket (audio frames)
    Media->>Bridge: usage records (minutes)
    Bridge->>Bridge: debit wallet (openai_realtime_minute)
    Note over Phone,OAI: AI agent and customer talk
    MCP->>MCP: terminate_call when done
```

Set `OPENAI_API_KEY` and an optional `WHATSAPP_MEDIA_BRIDGE_URL` (your
SIP / WebRTC <-> Realtime gateway). The MCP tool `answer_with_ai_agent`
returns `mode: "preview"` when no media gateway is configured — useful
for demoing the control plane without actually wiring audio.

---

## MCP tools (33 total)

### Messaging — 12 tools

| Tool | Purpose |
|---|---|
| `search_contacts` | Find contacts by name or phone |
| `list_messages` | Filter messages with date / chat / text + context windows |
| `list_chats` | List chats with last-message metadata |
| `get_chat` | Get a single chat's info |
| `get_direct_chat_by_contact` | Find a 1:1 chat by phone |
| `get_contact_chats` | All chats involving a contact |
| `get_last_interaction` | Most recent message with a contact |
| `get_message_context` | Surrounding messages for a target message |
| `send_message` | Send text to person or group |
| `send_file` | Send image / video / document / raw audio |
| `send_audio_message` | Send audio as a playable voice message (auto-transcoded) |
| `download_media` | Download received media to disk |

### Calling — 16 tools (multi-tenant)

Every Calling tool accepts an optional `tenant` slug. Omitted → uses `WHATSAPP_DEFAULT_TENANT`.

| Tool | Purpose |
|---|---|
| `list_whatsapp_tenants` | List configured tenants (secrets redacted) |
| `ping_whatsapp_tenant` | Validate credentials via Graph API |
| `get_admin_url` | Return the admin UI URL |
| `initiate_call` | Business-initiated outbound call (SDP optional) |
| `initiate_call_smart` | initiate_call **with guardrails** — checks permission, sends a permission request if missing |
| `pre_accept_call` | Reserve media path before answering |
| `accept_call` | Accept inbound call with SDP answer |
| `reject_call` | Reject inbound call |
| `terminate_call` | End an active call |
| `request_call_permission` | Ask a user to allow business calls |
| `get_call_permission` | Get permission state (live + cached) |
| `get_calling_settings` | Get tenant calling settings |
| `update_calling_settings` | Update tenant calling settings |
| `list_calls` | Local call history (filterable per-tenant) |
| `get_call` | One call's most recent state |
| `get_call_events` | Chronological webhook events for one call |

### Wallet + AI agent — 5 tools

| Tool | Purpose |
|---|---|
| `get_wallet` | Balance + 30-day usage rollup + coverage estimate |
| `top_up_wallet` | Add credit (manual today, Stripe-ready interface) |
| `list_wallet_transactions` | Last 200 credit/debit transactions |
| `answer_with_ai_agent` | Route inbound call audio to OpenAI Realtime API |
| `get_ai_session` | Status of an active AI voice session |

---

## Configuration

`.env` is optional. Everything you need lives in the admin UI. But for
non-interactive setups:

```bash
cp .env.example .env
```

| Variable | Purpose |
|---|---|
| `ADMIN_USER`, `ADMIN_PASS` | Basic Auth for the `/admin` panel |
| `WHATSAPP_BRIDGE_URL` | Where the MCP server reaches the bridge (default `http://localhost:8080`) |
| `WHATSAPP_DEFAULT_TENANT` | Tenant slug used when an MCP tool omits `tenant` (default `default`) |
| `WHATSAPP_GRAPH_API_BASE` | Override Graph API host |
| `WHATSAPP_CLOUD_API_TIMEOUT` | HTTP timeout in seconds (default 30) |
| `WHATSAPP_PHONE_NUMBER_ID`, `WHATSAPP_WABA_ID`, `WHATSAPP_APP_ID`, `WHATSAPP_ACCESS_TOKEN`, `WHATSAPP_APP_SECRET`, `WHATSAPP_WEBHOOK_VERIFY_TOKEN`, `WHATSAPP_GRAPH_API_VERSION` | Optional first-boot seed values for a `default` tenant. Admin UI is the source of truth afterwards. |

---

## Make targets

```
make up         # docker compose up (no tunnel)
make tunnel     # docker compose up + Cloudflare quick tunnel
make down       # stop, keep data
make reset      # stop AND wipe SQLite (destructive)
make logs       # tail bridge logs
make tunnel-url # print the active trycloudflare URL
make mcp        # wire Claude Desktop config
make doctor     # run diagnostic checks
make status     # health snapshot
make native     # run the native (non-Docker) installer
make rebuild    # docker build --no-cache
make shell      # shell into the bridge container
```

---

## Multi-tenant model

```mermaid
flowchart LR
    subgraph "Tenant: acme"
      a_pn[Phone Number A]
      a_app[Meta App A]
    end
    subgraph "Tenant: globex"
      g_pn[Phone Number G]
      g_app[Meta App G]
    end

    a_app -->|webhook| URL1["/webhook/acme"]
    g_app -->|webhook| URL2["/webhook/globex"]

    URL1 --> Bridge
    URL2 --> Bridge

    subgraph Bridge["bridge :8080"]
      router{slug router}
      hmac{verify HMAC<br/>per-tenant app_secret}
      sqlite[(SQLite<br/>tenant_id-tagged rows)]
    end

    router --> hmac --> sqlite
```

Each tenant has:

- A unique URL slug (e.g. `acme`, `globex`).
- Its own `app_secret` → its own HMAC-SHA256 verification key.
- Its own webhook URL (`/webhook/{slug}`) — you give this to Meta.
- Independent call permissions, settings, and call history.

When an MCP tool is invoked with `tenant="acme"`, the Python client reads
the acme config from the bridge and signs Graph API calls with the acme
access token. No tenant secrets are ever shared with the LLM.

---

## Security notes

> This MCP is subject to the **lethal trifecta** — an LLM with access to
> private data, untrusted content, and an outbound channel can be coerced
> by prompt injection into exfiltrating data. Review MCP tool calls before
> approving them, especially `send_message`, `send_file`, and `initiate_call`.

- **Default admin credentials** (`admin / changeme`) trigger a loud banner. Change `ADMIN_USER` / `ADMIN_PASS` before exposing the bridge beyond localhost.
- **Webhook bodies are HMAC-SHA256 verified** against the per-tenant `app_secret`.
- **Access tokens live in `whatsapp-bridge/store/messages.db`** — protect that file. Database files are git-ignored by default.
- **Idempotent schema migrations** — `CREATE TABLE IF NOT EXISTS` + best-effort `ALTER TABLE`. Boot is safe on existing databases.
- **No destructive operations at boot** — `make reset` is the explicit wipe.

---

## Troubleshooting

| Symptom | Fix |
|---|---|
| Admin shows a yellow "default credentials" banner | Set `ADMIN_USER` and `ADMIN_PASS` in `.env` |
| Tenant card shows "Webhook: Not subscribed" | Tenant > Subscribe webhook (need `app_id`, `waba_id`, public callback URL) |
| Doctor shows "no public tunnel detected" | `make tunnel`, then read `make tunnel-url` |
| Graph API error code `190` | Access token is invalid or expired — regenerate from Meta |
| `tenant_not_configured` from an MCP tool | Open `/admin` and complete the tenant, or pass `tenant=<slug>` |
| Personal WhatsApp QR doesn't appear | Restart the bridge. If using Docker, the QR shows in `/admin` automatically |
| Webhook returns 401 | App secret mismatch — re-paste it in the tenant editor |
| Webhook returns 503 | Tenant exists but app_secret or webhook_verify_token is missing |

For everything else: run `make doctor` and follow the hints. Each finding
includes an actionable fix.

---

## Project layout

```
whatsapp-mcp/
├── whatsapp-bridge/           # Go: whatsmeow + Cloud API webhook + admin UI
│   ├── main.go                #   - whatsmeow event loop, history sync
│   ├── calling.go             #   - tenants table + webhook ingest
│   ├── admin.go               #   - /admin UI, CRUD, wizard endpoints
│   ├── qrcode.go              #   - browser QR for personal-WhatsApp link
│   ├── Dockerfile             #   - multi-stage Alpine build
│   └── go.mod
├── whatsapp-mcp-server/       # Python: 28 MCP tools
│   ├── main.py                #   - FastMCP, all @mcp.tool entry points
│   ├── whatsapp.py            #   - personal-WhatsApp messaging
│   ├── calling.py             #   - high-level Cloud API operations
│   ├── cloud_api.py           #   - thin Graph API client
│   ├── audio.py               #   - ffmpeg → Opus transcoding
│   └── pyproject.toml
├── scripts/
│   └── install_mcp.py         # Idempotent Claude Desktop config writer
├── docker-compose.yml         # bridge + cloudflared sidecar (profile)
├── Makefile                   # make up / down / mcp / doctor / ...
├── install.sh                 # Native installer (no Docker)
├── .env.example               # All configurable env vars
└── README.md                  # You are here.
```

---

## License

MIT — see [LICENSE](LICENSE). Copyright (c) 2026 Vishal Mishra.
