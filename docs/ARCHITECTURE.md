# Architecture

A deep tour of how WhatsApp MCP is wired. If the [README](../README.md) gets
you running, this doc explains *why* the pieces look the way they do.

## The three processes

```mermaid
flowchart LR
    subgraph Always["Long-running"]
      bridge["Go bridge<br/>:8080"]
      cf["cloudflared sidecar<br/>(optional)"]
    end

    subgraph PerSession["Per Claude session"]
      mcp["Python MCP server<br/>(stdio)"]
    end

    subgraph External["External"]
      meta["Meta Graph API"]
      hooks["Meta webhooks"]
      claude["Claude Desktop"]
    end

    claude -->|stdio| mcp
    mcp -->|HTTP| bridge
    bridge -->|HTTPS| meta
    hooks -->|HTTPS POST| cf --> bridge
    bridge --> wm[("whatsmeow<br/>WebSocket")]
```

- **Go bridge** — always-on. Owns whatsmeow's WebSocket, the SQLite store,
  the admin UI, the webhook receiver, and all server-side HMAC validation.
- **Python MCP server** — stdio-spawned by Claude per session. Stateless.
  Pulls tenant config from the bridge per request so admin edits take
  effect immediately.
- **cloudflared sidecar** — only when you opt in. Exposes the bridge's
  `:8080` to a public `https://*.trycloudflare.com` URL so Meta can POST
  webhooks to your dev machine.

## Why split Go + Python?

| Concern | Why it lives in Go | Why it doesn't fit Python |
|---|---|---|
| whatsmeow client | Reference impl is Go; needs CGO for go-sqlite3 | No mature whatsmeow port |
| Long-running WebSocket | Native goroutine + channels | Async, but adds an asyncio surface for stdio MCP |
| HMAC validation on webhook | crypto/hmac is stdlib | Doable, but adds latency to stdio path |
| MCP tool surface | — | FastMCP is the canonical implementation |
| Tool ergonomics | — | Python is what Claude users expect for MCP servers |

The split also means: starting Claude Desktop doesn't depend on the bridge
running — the MCP process boots, tries to call the bridge, and surfaces a
clean `tenant_not_configured` if not. No spawn-order coupling.

## Data model

```mermaid
erDiagram
    tenants ||--o{ calls : "tenant_id"
    tenants ||--o{ call_events : "tenant_id"
    tenants ||--o{ call_permissions : "tenant_id"
    chats ||--o{ messages : "chat_jid"

    tenants {
      int id PK
      text slug UK
      text name
      text phone_number_id
      text waba_id
      text app_id
      text access_token
      text app_secret
      text webhook_verify_token
      text graph_api_version
      int  is_active
      int  webhook_subscribed
    }
    calls {
      text call_id PK
      int  tenant_id FK
      text direction
      text status
      text from_phone
      text to_phone
      int  duration_seconds
      text sdp_type
      text sdp_body
    }
    call_events {
      int  id PK
      int  tenant_id FK
      text call_id
      text event_type
      text payload_json
    }
    call_permissions {
      int  tenant_id FK
      text wa_id
      text status
      text expiration_timestamp
    }
    chats {
      text jid PK
      text name
      text last_message_time
    }
    messages {
      text id
      text chat_jid FK
      text sender
      text content
      text media_type
    }
```

All migrations are **idempotent** (`CREATE TABLE IF NOT EXISTS` plus
best-effort `ALTER TABLE ADD COLUMN`). Restarting the bridge against an
existing database never wipes state. Use `make reset` to nuke deliberately.

## Outbound call lifecycle

```mermaid
sequenceDiagram
    participant LLM
    participant MCP as MCP server
    participant Bridge
    participant Graph as Graph API
    participant Meta as Meta backend
    participant Phone as Customer phone

    LLM->>MCP: initiate_call_smart(to)
    MCP->>Bridge: GET /api/tenants/{slug}
    Bridge-->>MCP: token, phone_number_id, graph version
    MCP->>Graph: GET /call_permissions
    Graph-->>MCP: status
    alt no permission
        MCP->>Graph: POST /messages (call_permission_request)
        Note over Phone: user sees prompt
        Phone-->>Meta: ACCEPT
        Meta->>Bridge: webhook (call_permission_update)
        Bridge->>Bridge: persist permission
        MCP-->>LLM: {placed: false, permission_request_sent: true}
    else permission ok
        MCP->>Graph: POST /{phone_number_id}/calls (action=connect)
        Graph-->>MCP: call_id
        Meta->>Bridge: webhook (call_connect, status, terminate...)
        Bridge->>Bridge: upsert call + events
        MCP-->>LLM: {placed: true, call_id}
    end
```

## Inbound call lifecycle

```mermaid
sequenceDiagram
    participant Phone as Customer phone
    participant Meta
    participant Bridge
    participant LLM

    Phone->>Meta: place call to business
    Meta->>Bridge: POST /webhook/{slug} (call_connect with SDP offer)
    Bridge->>Bridge: HMAC verify, upsert call
    LLM->>MCP: list_calls(tenant=slug)
    MCP->>Bridge: GET /api/calls?tenant=slug
    Bridge-->>MCP: pending inbound call rows
    LLM->>MCP: accept_call(call_id, sdp=answer)
    MCP->>Graph: POST /{phone_number_id}/calls action=accept
    Graph-->>Meta: SDP answer
    Meta-->>Phone: connected
```

Note that **media flows separately**. The MCP only handles signaling SDP —
your media gateway (SIP / WebRTC / Asterisk / Janus) terminates the actual
audio. Meta's role ends once SDP is exchanged.

## Multi-tenant routing

```mermaid
flowchart TB
    inbound[Inbound webhook POST]
    inbound --> path{Which /webhook/{slug}?}
    path -->|/webhook/acme|   t1[Lookup tenant 'acme']
    path -->|/webhook/globex| t2[Lookup tenant 'globex']
    t1 --> verify1[HMAC verify with acme.app_secret]
    t2 --> verify2[HMAC verify with globex.app_secret]
    verify1 --> ingest1[Ingest tagged with tenant_id=acme.id]
    verify2 --> ingest2[Ingest tagged with tenant_id=globex.id]
    ingest1 --> sqlite[(SQLite)]
    ingest2 --> sqlite
```

This is why each tenant has its own webhook URL slug — it sidesteps the
classic Catch-22 where you can't pick an HMAC key until you've parsed the
JSON (and you can't trust the JSON until you've verified HMAC).

## Configuration sources

```mermaid
flowchart LR
    env[".env file"]
    seed["First-boot seed"]
    admin["Admin UI"]
    db[(tenants table)]
    mcp["MCP server"]

    env -->|on empty tenants table| seed --> db
    admin -->|CRUD| db
    db -->|fetched per call| mcp
```

The admin UI is the source of truth. Env vars exist only to bootstrap a
fresh install. Editing `.env` after first boot has no effect on existing
tenants — you must edit them in `/admin`.

## Why fetch tenant config per-request?

Two reasons:

1. **Live admin edits.** If you rotate an access token in the admin UI,
   the next MCP call picks it up immediately. No restart, no cache stale.
2. **Stateless MCP process.** Claude Desktop spawns a fresh MCP process
   per session. We don't want to maintain a long-lived in-memory tenant
   cache in something that lives for milliseconds.

The cost is one extra HTTP call per Graph API call. The bridge serves it
from an indexed SQLite query — negligible.

## Failure modes by component

| Component down | What still works | What breaks |
|---|---|---|
| Bridge | (none — MCP can't fetch tenant config) | All MCP tools return `tenant_not_configured` or transport error |
| cloudflared | Outbound calls (Graph API direct), admin UI, all messaging | Inbound call webhooks have no public path |
| Meta Cloud API | Personal-WhatsApp messaging tools | All Calling tools |
| Personal WhatsApp link | All Calling tools, admin UI | The 12 personal-messaging tools |
| SQLite file deleted | Bridge re-creates schema; tenants must be re-added | Call/message history is gone |

## Where to look in the code

| Question | File |
|---|---|
| "How does whatsmeow connect?" | `whatsapp-bridge/main.go` (main + handleMessage) |
| "How is the calls schema migrated?" | `whatsapp-bridge/calling.go` (`EnsureCallingSchema`) |
| "How is a webhook verified?" | `whatsapp-bridge/calling.go` (`verifyHubSignature`, `webhookHandler`) |
| "How does the admin UI render the QR?" | `whatsapp-bridge/qrcode.go` + `admin.go` (QR handlers) |
| "How is tenant CRUD wired?" | `whatsapp-bridge/admin.go` (`/admin/api/tenants`) |
| "How does an MCP tool initiate a call?" | `whatsapp-mcp-server/cloud_api.py` + `calling.py` |
| "How are MCP tools registered?" | `whatsapp-mcp-server/main.py` (every `@mcp.tool`) |
