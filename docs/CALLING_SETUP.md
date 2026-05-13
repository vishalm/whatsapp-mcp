# Cloud API Calling — setup walkthrough

A no-shortcut guide to going from "I have nothing" to "an LLM placed a real
WhatsApp call". You'll do this once per WhatsApp Business phone number you
want to use.

## What you'll need

- A WhatsApp Business Account (WABA). Free to create, takes minutes.
- A phone number registered with the Cloud API (not your personal one).
- A Meta App in the Meta for Developers console.
- A public URL pointing at your bridge (so Meta can deliver webhooks).
  We bundle Cloudflare quick tunnels — `make tunnel` gets you a URL with
  zero account setup.

## Step-by-step

```mermaid
flowchart TB
    A["1. Create / pick a Meta App"]
    B["2. Add WhatsApp product to the app"]
    C["3. Connect a phone number (or pick test number)"]
    D["4. Generate Access Token + grab App Secret"]
    E["5. Open localhost:8080/admin → +New tenant"]
    F["6. Paste values → Probe token → Test connection"]
    G["7. Start tunnel (make tunnel)"]
    H["8. Subscribe webhook (one click)"]
    I["9. Send test call / permission request"]

    A --> B --> C --> D --> E --> F --> G --> H --> I
```

### 1. Create / pick a Meta App

Open the Meta for Developers console (deep-linked from the admin wizard).
Either pick an existing app or create a new "Business" type app. Note the
**App ID** and **App Secret** — the wizard can auto-detect App ID from
your access token in a moment.

### 2. Add the WhatsApp product

In your app's left rail, click "Add product" and pick **WhatsApp**. This
creates a WhatsApp Business Account if you don't have one and gives you a
free test phone number.

### 3. Connect a phone number

For testing, the free Meta-provided test number is fine. For production,
register your real business phone via "API Setup". Copy:

- **Phone Number ID** (a 15-ish digit number)
- **WhatsApp Business Account ID** (also a 15-ish digit number)

### 4. Generate an access token

In "API Setup" you'll see a short-lived 24h access token — good for
playing. For production, create a **System User** under Business Settings,
generate a **never-expires token**, and use that. The token needs at
least `whatsapp_business_messaging` and `whatsapp_business_management`
permissions.

Grab the **App Secret** from your app's Settings > Basic page (you'll
need to click "Show"). The bridge uses it to verify HMAC signatures on
incoming webhooks.

### 5. Open the admin panel → + New tenant

Default URL: <http://localhost:8080/admin> (credentials `admin/changeme`
on first boot — change them in `.env`).

Click **+ New tenant**. The drawer asks for:

| Field | Where you got it |
|---|---|
| Slug | You pick (URL-safe, e.g. `acme`) |
| Display name | You pick |
| Phone Number ID | Meta App > WhatsApp > API Setup |
| WABA ID | Same page |
| Meta App ID | Meta App > Settings > Basic (or use **Probe** below) |
| Access Token | Meta App > System Users (or 24h dev token) |
| App Secret | Meta App > Settings > Basic |
| Webhook Verify Token | Leave blank → bridge auto-generates |
| Graph API version | `v22.0` is the default |

Save the tenant.

### 6. Probe + test connection

Two buttons in the tenant drawer:

- **Probe & auto-fill App ID** — pastes your token at Graph's
  `/debug_token`, surfaces the app it belongs to, and writes the App ID
  into the field for you.
- **Test connection** — hits `/{phone_number_id}` on Graph API and shows
  the response. Green means you're good. Red means the token is wrong.

### 7. Start a tunnel

If your bridge runs on localhost (laptop / dev machine), Meta can't reach
it. Easiest fix:

```bash
make tunnel
make tunnel-url       # prints the public https://*.trycloudflare.com URL
```

If the bridge detects an active Cloudflare tunnel, it auto-prefills the
callback URL field. Otherwise paste the URL plus `/webhook/<your-slug>`.

### 8. Subscribe the webhook

In the tenant drawer, expand **Subscribe webhook**, paste / accept the
callback URL, click **Subscribe webhook**. Behind the scenes the bridge:

1. Calls `POST /{app_id}/subscriptions` on Graph API with your callback
   URL, verify token, and the fields `calls`, `messages`,
   `message_template_status_update`.
2. Calls `POST /{waba_id}/subscribed_apps` to bind the WABA to your app.
3. Flips `webhook_subscribed = true` on the tenant.

You never visit Meta's webhook configuration page.

### 9. Send a test call (optional but recommended)

In the tenant drawer, expand **Send test call**. Enter a recipient phone
in E.164 (no `+`), and:

- **Send permission request** — sends the user a "Allow business to call
  you?" prompt. Recommended before the first call.
- **Place test call** — confirms and places a real outbound call. Standard
  Cloud API charges apply.

The doctor card at the top of the admin UI will update to "all green"
once everything is wired.

## What an MCP-driven call looks like

After the tenant is configured, an LLM can do this with no further setup:

```
You: "Call +14155551234 and ask them about their order."

Claude (using initiate_call_smart):
  → checks call permission
  → permission missing → sends call_permission_request
  → responds: "I sent them a permission request. I'll place the call
              once they accept (you'll see a permission_update webhook)."

[user accepts on their phone]

You: "Place the call now."

Claude (using initiate_call):
  → calls Graph API POST /calls action=connect
  → returns call_id
  → can list_calls / get_call_events to watch progress
```

## Troubleshooting

| Symptom | Fix |
|---|---|
| Probe says "token invalid" | Regenerate the token in Meta's UI — short-lived tokens expire in 24h |
| Test connection 200s but Subscribe webhook fails | App is missing the `whatsapp_business_messaging` permission, or the tunnel URL isn't reachable from the public internet |
| Webhook never delivers | Run `make doctor`. Common: tunnel down, wrong slug in callback URL, app_secret mismatch |
| Call status stays at `ringing` forever | Your media gateway didn't answer with an SDP. The Calling API is signaling-only |

For deeper architecture details, see [docs/ARCHITECTURE.md](ARCHITECTURE.md).
