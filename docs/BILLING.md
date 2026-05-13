# Billing model

This bridge bills users via a **prepaid wallet** — the simplest model
that scales from a hobby self-host to a multi-tenant SaaS without
re-architecting.

## The mental model

```mermaid
flowchart LR
    subgraph PerTenant["One tenant"]
      W[(wallet<br/>balance_cents)]
      L[(usage_ledger)]
      T[(wallet_transactions)]
    end

    topup[Top-up] --> W
    msg[Send message] --> meter
    call[Call minute] --> meter
    ai[AI agent minute] --> meter
    meter --> L
    meter --> W
    W --> T
```

- **One number** per tenant: balance in cents. Always visible at the top
  of `/admin`.
- **Top up in bundles** — $10, $25, $100. Estimate of "what does this buy?"
  shown next to each bundle.
- **Every metered event** writes a row to `usage_ledger` and debits the
  wallet. Total transparency — admin UI shows the ledger.
- **Every wallet change** writes a row to `wallet_transactions`. Audit
  trail.

## What's metered

| Service | Source of truth | Trigger |
|---|---|---|
| `whatsapp_text_message` | MCP server | Every `send_message`, `send_file`, `send_audio_message` that returns success |
| `whatsapp_call_minute` | Bridge webhook | Every `call_terminate` webhook with a `duration > 0`. Idempotent — duplicate webhooks don't double-charge |
| `openai_realtime_minute` | Realtime adapter | Every N seconds the media gateway reports back AI talk time |

## Rate card

Default rate card lives at `/admin/api/rate-card`. JSON-encoded so you
can edit pricing without touching code:

```json
{
  "currency": "USD",
  "items": {
    "whatsapp_text_message":  {"unit": "message", "unit_cost_cents": 0.5,  "description": "..." },
    "whatsapp_call_minute":   {"unit": "minute",  "unit_cost_cents": 3.0,  "description": "..." },
    "openai_realtime_minute": {"unit": "minute",  "unit_cost_cents": 12.0, "description": "..." },
    "platform_fee_percent":   10
  },
  "bundles": [
    {"label": "$10",  "amount_cents": 1000,  "highlight": false},
    {"label": "$25",  "amount_cents": 2500,  "highlight": true},
    {"label": "$100", "amount_cents": 10000, "highlight": false}
  ]
}
```

Per-tenant overrides also work: `PUT /admin/api/tenants/{slug}/rate-card`.

## Platform fee

`platform_fee_percent` is applied on top of the per-unit rate. Default
10% — accounts for your overhead, Stripe fees when payments are wired,
and Cloud API rate-card drift.

## Coverage estimate

The admin UI shows "$10 ≈ N messages or M call minutes" computed from
the current rate card. Formula:

```
effective_rate = unit_cost_cents * (1 + platform_fee_percent / 100)
units_covered  = balance_cents / effective_rate
```

## Real payments

Today, `TopUpWallet` is a manual credit (recorded by the admin or via
the `top_up_wallet` MCP tool). Three integration paths are pre-shaped:

1. **Stripe Checkout** — replace the bundle button click with a Stripe
   Checkout session. The webhook handler calls `TopUpWallet` after
   payment confirmation. Same data model.
2. **Razorpay / Paddle / LemonSqueezy** — same pattern.
3. **Lightning** — out of scope today, possible later.

## Looking at the data directly

```bash
sqlite3 whatsapp-bridge/store/messages.db
.mode column
.headers on

SELECT t.slug, w.balance_cents, w.updated_at
FROM wallets w JOIN tenants t ON t.id = w.tenant_id;

SELECT service, SUM(units) units, SUM(cost_cents) cost_cents
FROM usage_ledger
WHERE recorded_at >= datetime('now', '-30 days')
GROUP BY service;

SELECT kind, amount_cents, balance_after_cents, memo, created_at
FROM wallet_transactions
ORDER BY created_at DESC LIMIT 20;
```

## API summary

| Endpoint | Method | What |
|---|---|---|
| `/admin/api/tenants/{slug}/wallet` | GET | Snapshot + usage rollups + coverage |
| `/admin/api/tenants/{slug}/wallet/top-up` | POST | `{amount_cents, memo}` |
| `/admin/api/tenants/{slug}/wallet/transactions` | GET | Last 200 transactions |
| `/admin/api/tenants/{slug}/rate-card` | GET/PUT | Per-tenant rate card |
| `/admin/api/rate-card` | GET/PUT | Default (global) rate card |
| `/admin/api/usage` | POST | `{tenant_slug, service, units}` — internal, used by MCP |
| `/admin/api/ops` | GET | Real-time operations stats |

All endpoints require Basic Auth (`ADMIN_USER`/`ADMIN_PASS`).

## Why prepaid?

- **No invoicing surprises.** Customers see exactly what they spend.
- **No churn from failed cards.** Run out of credit → calls just stop.
- **Trivial billing infrastructure.** No metered subscriptions, no
  recurring charges, no proration math.
- **Stripe-compatible later.** Top-up is a one-shot purchase, simpler
  than monthly subscriptions.
