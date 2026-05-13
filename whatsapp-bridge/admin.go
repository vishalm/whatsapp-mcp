package main

// Admin config page for tenant CRUD.
//
// Single-page HTML served at /admin with vanilla JS (no build step).
// REST API mounted at /admin/api/tenants. Protected by HTTP Basic Auth
// (ADMIN_USER / ADMIN_PASS env, defaults admin/changeme — a loud warning
// is printed at startup if defaults are in use, per project policy).

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// generateVerifyToken returns a random 32-char hex string for use as a
// webhook verify_token. We auto-generate one when a new tenant is created
// without supplying one, so the user has one less secret to invent.
func generateVerifyToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("auto-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// buildMCPSnippet returns ready-to-paste Claude Desktop config + a one-line
// shell command that wires it via scripts/install_mcp.py. The repo root is
// read from WHATSAPP_REPO_ROOT (set by docker-compose when bind-mounting) or
// falls back to a sensible default. Used by the "Connect Claude Desktop"
// tile in the admin UI.
func buildMCPSnippet() map[string]interface{} {
	repoRoot := os.Getenv("WHATSAPP_REPO_ROOT")
	if repoRoot == "" {
		// Try the directory containing this binary (native install).
		if wd, err := os.Getwd(); err == nil {
			// Walk up looking for a whatsapp-mcp-server sibling.
			candidate := wd
			for i := 0; i < 4; i++ {
				if _, err := os.Stat(candidate + "/whatsapp-mcp-server/main.py"); err == nil {
					repoRoot = candidate
					break
				}
				candidate = candidate + "/.."
			}
		}
	}
	if repoRoot == "" {
		repoRoot = "/PATH/TO/whatsapp-mcp"
	}
	jsonConfig := map[string]interface{}{
		"mcpServers": map[string]interface{}{
			"whatsapp": map[string]interface{}{
				"command": "uv",
				"args": []string{
					"--directory",
					repoRoot + "/whatsapp-mcp-server",
					"run",
					"main.py",
				},
			},
		},
	}
	cmd := fmt.Sprintf(
		"python3 \"%s/scripts/install_mcp.py\" --repo-root \"%s\" --client claude",
		repoRoot, repoRoot,
	)
	return map[string]interface{}{
		"repo_root":   repoRoot,
		"json_config": jsonConfig,
		"command":     cmd,
		"client_path_macos":   "~/Library/Application Support/Claude/claude_desktop_config.json",
		"client_path_windows": "%APPDATA%/Claude/claude_desktop_config.json",
	}
}

const defaultAdminUser = "admin"
const defaultAdminPass = "changeme"

type adminAuth struct {
	user string
	pass string
}

func loadAdminAuth() adminAuth {
	user := os.Getenv("ADMIN_USER")
	if user == "" {
		user = defaultAdminUser
	}
	pass := os.Getenv("ADMIN_PASS")
	if pass == "" {
		pass = defaultAdminPass
	}
	if user == defaultAdminUser && pass == defaultAdminPass {
		fmt.Println("=============================================================")
		fmt.Println("WARNING: admin panel is using DEFAULT credentials admin/changeme.")
		fmt.Println("Set ADMIN_USER and ADMIN_PASS env vars before exposing this bridge.")
		fmt.Println("=============================================================")
	}
	return adminAuth{user: user, pass: pass}
}

func (a adminAuth) check(r *http.Request) bool {
	u, p, ok := r.BasicAuth()
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(u), []byte(a.user)) == 1 &&
		subtle.ConstantTimeCompare([]byte(p), []byte(a.pass)) == 1
}

func requireAuth(w http.ResponseWriter, r *http.Request, auth adminAuth) bool {
	if auth.check(r) {
		return true
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="WhatsApp MCP Admin"`)
	http.Error(w, "Unauthorized", http.StatusUnauthorized)
	return false
}

// RegisterAdminRoutes mounts /admin (HTML) and /admin/api/* (REST) handlers.
func RegisterAdminRoutes(db *sql.DB) {
	auth := loadAdminAuth()

	http.HandleFunc("/admin", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, auth) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(adminHTML))
	})

	http.HandleFunc("/admin/", func(w http.ResponseWriter, r *http.Request) {
		// Trailing slash variant; serve same page
		if r.URL.Path == "/admin/" {
			if !requireAuth(w, r, auth) {
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(adminHTML))
			return
		}
		http.NotFound(w, r)
	})

	http.HandleFunc("/admin/api/tenants", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, auth) {
			return
		}
		switch r.Method {
		case http.MethodGet:
			ts, err := listTenants(db)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			out := make([]Tenant, 0, len(ts))
			for _, t := range ts {
				out = append(out, t.Redacted())
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(out)
		case http.MethodPost:
			var t Tenant
			if err := json.NewDecoder(r.Body).Decode(&t); err != nil {
				http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
				return
			}
			if t.GraphAPIVersion == "" {
				t.GraphAPIVersion = defaultGraphAPIVersion
			}
			t.Slug = strings.ToLower(strings.TrimSpace(t.Slug))
			saved, err := upsertTenant(db, t)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(saved.Redacted())
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	http.HandleFunc("/admin/api/tunnel-url", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, auth) {
			return
		}
		writeJSON(w, http.StatusOK, fetchTunnelURL())
	})

	http.HandleFunc("/admin/api/health", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, auth) {
			return
		}
		writeJSON(w, http.StatusOK, computeHealth(db, auth))
	})

	http.HandleFunc("/admin/api/doctor", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, auth) {
			return
		}
		writeJSON(w, http.StatusOK, computeDoctor(db, auth))
	})

	http.HandleFunc("/admin/api/whatsapp-qr.png", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, auth) {
			return
		}
		QRPNGHandler(w, r)
	})

	http.HandleFunc("/admin/api/whatsapp-status", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, auth) {
			return
		}
		QRStatusHandler(w, r)
	})

	http.HandleFunc("/admin/api/mcp-snippet", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, auth) {
			return
		}
		writeJSON(w, http.StatusOK, buildMCPSnippet())
	})

	http.HandleFunc("/admin/api/ops", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, auth) {
			return
		}
		writeJSON(w, http.StatusOK, computeOps(db))
	})

	// Usage recording endpoint used by the Python MCP server. Admin-auth so
	// it can't be called by random internet traffic if the bridge is exposed.
	http.HandleFunc("/admin/api/usage", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, auth) {
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			TenantSlug string  `json:"tenant_slug"`
			Service    string  `json:"service"`
			Units      float64 `json:"units"`
			UnitLabel  string  `json:"unit_label"`
			Reference  string  `json:"reference"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		if body.TenantSlug == "" || body.Service == "" || body.Units <= 0 {
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "message": "tenant_slug, service, units (>0) required"})
			return
		}
		t, err := LookupTenantBySlug(db, body.TenantSlug)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if t == nil {
			http.Error(w, "Tenant not found", http.StatusNotFound)
			return
		}
		cost, balance, err := RecordUsage(db, t.ID, body.Service, body.Units, body.UnitLabel, body.Reference)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":              true,
			"cost_cents":      cost,
			"balance_cents":   balance,
			"balance_display": formatMoney(balance, "USD"),
		})
	})

	// Wallet + rate-card endpoints. Per-tenant variants use the slug parser
	// already wired below under /admin/api/tenants/{slug}/...
	http.HandleFunc("/admin/api/rate-card", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, auth) {
			return
		}
		switch r.Method {
		case http.MethodGet:
			handleRateCardGet(w, r, db, "")
		case http.MethodPut:
			handleRateCardPut(w, r, db, "")
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	http.HandleFunc("/admin/api/_meta", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, auth) {
			return
		}
		var tenantCount int
		_ = db.QueryRow(`SELECT COUNT(*) FROM tenants`).Scan(&tenantCount)
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"using_default_credentials": auth.user == defaultAdminUser && auth.pass == defaultAdminPass,
			"tenant_count":              tenantCount,
			"version":                   "1.0.0",
		})
	})

	http.HandleFunc("/admin/api/tenants/", func(w http.ResponseWriter, r *http.Request) {
		if !requireAuth(w, r, auth) {
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/admin/api/tenants/")
		path = strings.TrimSuffix(path, "/")
		if path == "" {
			http.Error(w, "slug required", http.StatusBadRequest)
			return
		}
		// Optional sub-action: /{slug}/test
		parts := strings.SplitN(path, "/", 2)
		slug := parts[0]

		if len(parts) == 2 && parts[1] == "test" {
			if r.Method != http.MethodPost && r.Method != http.MethodGet {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			handleTenantTest(w, db, slug)
			return
		}

		if len(parts) == 2 && parts[1] == "subscribe-webhook" {
			if r.Method != http.MethodPost {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			handleSubscribeWebhook(w, r, db, slug)
			return
		}

		if len(parts) == 2 && parts[1] == "test-call" {
			if r.Method != http.MethodPost {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			handleTestCall(w, r, db, slug)
			return
		}

		if len(parts) == 2 && parts[1] == "send-permission-request" {
			if r.Method != http.MethodPost {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			handleSendPermissionRequest(w, r, db, slug)
			return
		}

		if len(parts) == 2 && parts[1] == "probe-token" {
			if r.Method != http.MethodPost {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			handleProbeToken(w, r, db, slug)
			return
		}

		if len(parts) == 2 && parts[1] == "wallet" {
			if r.Method != http.MethodGet {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			handleWalletGet(w, r, db, slug)
			return
		}

		if len(parts) == 2 && parts[1] == "wallet/top-up" {
			if r.Method != http.MethodPost {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			handleWalletTopUp(w, r, db, slug)
			return
		}

		if len(parts) == 2 && parts[1] == "wallet/transactions" {
			if r.Method != http.MethodGet {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			handleWalletTransactions(w, r, db, slug)
			return
		}

		if len(parts) == 2 && parts[1] == "rate-card" {
			switch r.Method {
			case http.MethodGet:
				handleRateCardGet(w, r, db, slug)
			case http.MethodPut:
				handleRateCardPut(w, r, db, slug)
			default:
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			}
			return
		}

		switch r.Method {
		case http.MethodGet:
			t, err := LookupTenantBySlug(db, slug)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if t == nil {
				http.Error(w, "Tenant not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(t.Redacted())
		case http.MethodPut:
			var t Tenant
			if err := json.NewDecoder(r.Body).Decode(&t); err != nil {
				http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
				return
			}
			t.Slug = slug
			if t.GraphAPIVersion == "" {
				t.GraphAPIVersion = defaultGraphAPIVersion
			}
			saved, err := upsertTenant(db, t)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(saved.Redacted())
		case http.MethodDelete:
			if err := deleteTenant(db, slug); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})
}

// handleTenantTest does a lightweight Graph API ping to validate the tenant's
// credentials: it fetches the phone number metadata.
func handleTenantTest(w http.ResponseWriter, db *sql.DB, slug string) {
	t, err := LookupTenantBySlug(db, slug)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if t == nil {
		http.Error(w, "Tenant not found", http.StatusNotFound)
		return
	}
	if t.AccessToken == "" || t.PhoneNumberID == "" {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":      false,
			"message": "access_token and phone_number_id are required to test",
		})
		return
	}
	url := fmt.Sprintf("https://graph.facebook.com/%s/%s?fields=display_phone_number,verified_name,quality_rating",
		t.GraphAPIVersion, t.PhoneNumberID)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}
	req.Header.Set("Authorization", "Bearer "+t.AccessToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}
	defer resp.Body.Close()
	var body map[string]interface{}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":          resp.StatusCode == 200,
		"status_code": resp.StatusCode,
		"response":    body,
	})
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// graphRequest is a tiny Graph API helper used by the wizard endpoints below.
// Returns status code, decoded body, and any transport error.
func graphRequest(method, url, accessToken string, body interface{}) (int, map[string]interface{}, error) {
	var reqBody io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reqBody = bytes.NewReader(buf)
	}
	req, err := http.NewRequest(method, url, reqBody)
	if err != nil {
		return 0, nil, err
	}
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	dec := json.NewDecoder(resp.Body)
	if err := dec.Decode(&out); err != nil && err != io.EOF {
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, map[string]interface{}{"raw": string(raw)}, nil
	}
	return resp.StatusCode, out, nil
}

// handleSubscribeWebhook subscribes the tenant's Meta App to the `calls` and
// `messages` webhook fields. The webhook URL is taken from the request body
// (the wizard supplies the public tunnel URL) and saved on the tenant.
func handleSubscribeWebhook(w http.ResponseWriter, r *http.Request, db *sql.DB, slug string) {
	t, err := LookupTenantBySlug(db, slug)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if t == nil {
		http.Error(w, "Tenant not found", http.StatusNotFound)
		return
	}
	missing := []string{}
	if t.AppID == "" {
		missing = append(missing, "app_id")
	}
	if t.AccessToken == "" {
		missing = append(missing, "access_token")
	}
	if t.WABAID == "" {
		missing = append(missing, "waba_id")
	}
	if t.WebhookVerifyToken == "" {
		missing = append(missing, "webhook_verify_token")
	}
	if len(missing) > 0 {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":      false,
			"message": "Tenant is missing required fields: " + strings.Join(missing, ", "),
		})
		return
	}

	var body struct {
		CallbackURL string `json:"callback_url"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	body.CallbackURL = strings.TrimSpace(body.CallbackURL)
	if body.CallbackURL == "" {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":      false,
			"message": "callback_url is required. Start a tunnel (e.g. cloudflared) and pass the public URL plus /webhook/" + t.Slug,
		})
		return
	}

	// Step 1: subscribe the WhatsApp Business Account on the Meta App.
	// POST /{app_id}/subscriptions  with object=whatsapp_business_account
	subscribeURL := fmt.Sprintf("https://graph.facebook.com/%s/%s/subscriptions",
		t.GraphAPIVersion, url.PathEscape(t.AppID))
	subscribeBody := map[string]interface{}{
		"object":       "whatsapp_business_account",
		"callback_url": body.CallbackURL,
		"verify_token": t.WebhookVerifyToken,
		"fields":       "calls,messages,message_template_status_update",
		"access_token": t.AccessToken,
	}
	subStatus, subResp, subErr := graphRequest("POST", subscribeURL, t.AccessToken, subscribeBody)
	if subErr != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok": false, "stage": "app_subscriptions", "message": subErr.Error(),
		})
		return
	}

	// Step 2: tell the WABA to subscribe to the Meta App for events.
	// POST /{waba_id}/subscribed_apps
	wabaSubURL := fmt.Sprintf("https://graph.facebook.com/%s/%s/subscribed_apps",
		t.GraphAPIVersion, url.PathEscape(t.WABAID))
	wabaStatus, wabaResp, wabaErr := graphRequest("POST", wabaSubURL, t.AccessToken, nil)

	overallOK := subStatus < 400 && wabaErr == nil && wabaStatus < 400
	if overallOK {
		_ = markWebhookSubscribed(db, slug, true)
	}

	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":               overallOK,
		"app_subscription": map[string]interface{}{"status": subStatus, "body": subResp},
		"waba_subscribed_apps": map[string]interface{}{
			"status": wabaStatus, "body": wabaResp, "error": errString(wabaErr),
		},
		"callback_url": body.CallbackURL,
	})
}

// handleTestCall places an outbound business-initiated call from the tenant's
// phone number to a "to" number supplied in the request body. Used by the
// wizard's "Send test call" button.
func handleTestCall(w http.ResponseWriter, r *http.Request, db *sql.DB, slug string) {
	t, err := LookupTenantBySlug(db, slug)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if t == nil {
		http.Error(w, "Tenant not found", http.StatusNotFound)
		return
	}
	if t.AccessToken == "" || t.PhoneNumberID == "" {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok": false, "message": "access_token and phone_number_id are required",
		})
		return
	}
	var body struct {
		To  string `json:"to"`
		SDP string `json:"sdp,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	body.To = strings.TrimSpace(body.To)
	if body.To == "" {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "message": "`to` is required (recipient phone, E.164 without +)"})
		return
	}
	callURL := fmt.Sprintf("https://graph.facebook.com/%s/%s/calls",
		t.GraphAPIVersion, url.PathEscape(t.PhoneNumberID))
	payload := map[string]interface{}{
		"messaging_product":          "whatsapp",
		"to":                         body.To,
		"action":                     "connect",
		"biz_opaque_callback_data":   "admin_test_call",
	}
	if body.SDP != "" {
		payload["session"] = map[string]interface{}{"sdp_type": "offer", "sdp": body.SDP}
	}
	status, resp, err := graphRequest("POST", callURL, t.AccessToken, payload)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":         err == nil && status < 400,
		"status":     status,
		"response":   resp,
		"error":      errString(err),
		"hint":       "If permission is missing, send a call_permission_request first.",
	})
}

// handleSendPermissionRequest sends a call_permission_request message to a user.
func handleSendPermissionRequest(w http.ResponseWriter, r *http.Request, db *sql.DB, slug string) {
	t, err := LookupTenantBySlug(db, slug)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if t == nil {
		http.Error(w, "Tenant not found", http.StatusNotFound)
		return
	}
	if t.AccessToken == "" || t.PhoneNumberID == "" {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "message": "access_token and phone_number_id are required"})
		return
	}
	var body struct {
		To string `json:"to"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	body.To = strings.TrimSpace(body.To)
	if body.To == "" {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "message": "`to` is required"})
		return
	}
	msgURL := fmt.Sprintf("https://graph.facebook.com/%s/%s/messages",
		t.GraphAPIVersion, url.PathEscape(t.PhoneNumberID))
	payload := map[string]interface{}{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
		"to":                body.To,
		"type":              "call_permission_request",
	}
	status, resp, err := graphRequest("POST", msgURL, t.AccessToken, payload)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok": err == nil && status < 400, "status": status, "response": resp, "error": errString(err),
	})
}

// fetchTunnelURL polls a cloudflared metrics endpoint to discover the active
// quick-tunnel URL. Returns {"available": false} if the metrics server is not
// reachable. The cloudflared sidecar in docker-compose exposes this on port 2000.
func fetchTunnelURL() map[string]interface{} {
	metricsBase := os.Getenv("WHATSAPP_TUNNEL_METRICS_URL")
	if metricsBase == "" {
		metricsBase = "http://localhost:2000"
	}
	client := &http.Client{Timeout: 2 * time.Second}
	// Cloudflared exposes /metrics; the tunnel URL is logged but not exposed
	// directly. We can probe /ready and surface a hint to the user.
	resp, err := client.Get(metricsBase + "/ready")
	if err != nil {
		return map[string]interface{}{"available": false, "hint": "cloudflared not reachable at " + metricsBase}
	}
	defer resp.Body.Close()
	rawBody, _ := io.ReadAll(resp.Body)
	bodyText := string(rawBody)
	// cloudflared exposes an additional /quicktunnel endpoint on newer
	// versions; if present we can read the URL straight from it.
	qt, err := client.Get(metricsBase + "/quicktunnel")
	if err == nil {
		defer qt.Body.Close()
		var qtBody map[string]interface{}
		if json.NewDecoder(qt.Body).Decode(&qtBody) == nil {
			if hostname, ok := qtBody["hostname"].(string); ok && hostname != "" {
				return map[string]interface{}{
					"available": true,
					"url":       "https://" + hostname,
					"source":    "cloudflared /quicktunnel",
				}
			}
		}
	}
	// Fallback: just report cloudflared is alive so the UI knows to ask the
	// user to paste the URL from `docker compose logs cloudflared`.
	return map[string]interface{}{
		"available":      false,
		"ready":          resp.StatusCode == 200,
		"metrics_status": resp.StatusCode,
		"hint":           "Cloudflared is up but the public URL is only in its logs. Run: docker compose logs cloudflared | grep trycloudflare",
		"raw":            bodyText,
	}
}

func errString(e error) string {
	if e == nil {
		return ""
	}
	return e.Error()
}

// handleProbeToken calls Graph API /debug_token with the tenant's access
// token to derive the Meta App ID (and surface scopes/expiry to the user).
// If the request body contains {"access_token": "..."} that overrides the
// stored token — used when the wizard wants to validate a token before
// saving the tenant.
func handleProbeToken(w http.ResponseWriter, r *http.Request, db *sql.DB, slug string) {
	t, err := LookupTenantBySlug(db, slug)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if t == nil {
		http.Error(w, "Tenant not found", http.StatusNotFound)
		return
	}
	token := t.AccessToken
	var body struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if body.AccessToken != "" && body.AccessToken != "***" {
		token = body.AccessToken
	}
	if token == "" {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "message": "no access token available to probe"})
		return
	}

	gv := t.GraphAPIVersion
	if gv == "" {
		gv = defaultGraphAPIVersion
	}
	probeURL := fmt.Sprintf(
		"https://graph.facebook.com/%s/debug_token?input_token=%s&access_token=%s",
		gv, url.QueryEscape(token), url.QueryEscape(token),
	)
	status, resp, err := graphRequest("GET", probeURL, "", nil)
	if err != nil || status >= 400 {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"ok":       false,
			"status":   status,
			"response": resp,
			"error":    errString(err),
			"message":  "Token probe failed — check the access token is valid.",
		})
		return
	}
	// /debug_token returns { "data": { "app_id": "...", "type": "...", "scopes": [], "expires_at": N, ... } }
	data, _ := resp["data"].(map[string]interface{})
	appID, _ := data["app_id"].(string)
	out := map[string]interface{}{
		"ok":          true,
		"app_id":      appID,
		"data":        data,
		"updated":     false,
	}
	// If we successfully derived an app_id and the tenant currently has no
	// app_id stored, persist it. The wizard can then continue without the
	// user looking it up manually.
	if appID != "" && t.AppID == "" {
		if _, err := db.Exec(`UPDATE tenants SET app_id = ?, updated_at = CURRENT_TIMESTAMP WHERE slug = ?`, appID, slug); err == nil {
			out["updated"] = true
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------- Health + Doctor diagnostics ----------

// HealthSnapshot summarizes operational state of the bridge for the admin UI.
type HealthSnapshot struct {
	Version            string `json:"version"`
	WhatsAppLoggedIn   bool   `json:"whatsapp_logged_in"`
	WhatsAppHasQR      bool   `json:"whatsapp_has_qr"`
	TenantCount        int    `json:"tenant_count"`
	ActiveTenantCount  int    `json:"active_tenant_count"`
	SubscribedCount    int    `json:"webhook_subscribed_count"`
	LastWebhookAt      string `json:"last_webhook_at,omitempty"`
	LastWebhookAgeSecs int64  `json:"last_webhook_age_secs,omitempty"`
	TunnelAvailable    bool   `json:"tunnel_available"`
	TunnelURL          string `json:"tunnel_url,omitempty"`
	UsingDefaultAdmin  bool   `json:"using_default_admin_credentials"`
}

func computeHealth(db *sql.DB, auth adminAuth) HealthSnapshot {
	qrCode, loggedIn, _ := globalQR.Snapshot()
	hs := HealthSnapshot{
		Version:           "1.0.0",
		WhatsAppLoggedIn:  loggedIn,
		WhatsAppHasQR:     qrCode != "",
		UsingDefaultAdmin: auth.user == defaultAdminUser && auth.pass == defaultAdminPass,
	}
	_ = db.QueryRow(`SELECT COUNT(*) FROM tenants`).Scan(&hs.TenantCount)
	_ = db.QueryRow(`SELECT COUNT(*) FROM tenants WHERE is_active = 1`).Scan(&hs.ActiveTenantCount)
	_ = db.QueryRow(`SELECT COUNT(*) FROM tenants WHERE webhook_subscribed = 1`).Scan(&hs.SubscribedCount)
	var lastTS sql.NullString
	if err := db.QueryRow(`SELECT MAX(received_at) FROM call_events`).Scan(&lastTS); err == nil && lastTS.Valid {
		hs.LastWebhookAt = lastTS.String
		if t, perr := time.Parse(time.RFC3339, lastTS.String); perr == nil {
			hs.LastWebhookAgeSecs = int64(time.Since(t).Seconds())
		} else if t, perr := time.Parse("2006-01-02 15:04:05", lastTS.String); perr == nil {
			hs.LastWebhookAgeSecs = int64(time.Since(t).Seconds())
		}
	}
	tunnel := fetchTunnelURL()
	if v, ok := tunnel["available"].(bool); ok && v {
		hs.TunnelAvailable = true
		if s, ok := tunnel["url"].(string); ok {
			hs.TunnelURL = s
		}
	}
	return hs
}

// DoctorItem is a single diagnostic finding (one row in /admin/api/doctor).
type DoctorItem struct {
	ID      string `json:"id"`
	Level   string `json:"level"`   // 'ok' | 'warn' | 'fail'
	Title   string `json:"title"`
	Message string `json:"message,omitempty"`
	Hint    string `json:"hint,omitempty"`
}

func computeDoctor(db *sql.DB, auth adminAuth) []DoctorItem {
	items := []DoctorItem{}
	hs := computeHealth(db, auth)

	// Admin credentials
	if hs.UsingDefaultAdmin {
		items = append(items, DoctorItem{
			ID: "admin_creds", Level: "warn",
			Title: "Default admin credentials are in use",
			Hint:  "Set ADMIN_USER and ADMIN_PASS environment variables before exposing the bridge beyond localhost.",
		})
	} else {
		items = append(items, DoctorItem{ID: "admin_creds", Level: "ok", Title: "Custom admin credentials configured"})
	}

	// whatsmeow link
	if hs.WhatsAppLoggedIn {
		items = append(items, DoctorItem{ID: "whatsmeow", Level: "ok", Title: "Personal WhatsApp is linked"})
	} else if hs.WhatsAppHasQR {
		items = append(items, DoctorItem{
			ID: "whatsmeow", Level: "warn",
			Title: "Personal WhatsApp is waiting for QR scan",
			Hint:  "Scan the QR on this page with WhatsApp > Linked devices.",
		})
	} else {
		items = append(items, DoctorItem{
			ID: "whatsmeow", Level: "warn",
			Title: "Personal WhatsApp not linked yet",
			Hint:  "The bridge will print a QR once the WhatsApp client requests one. Restart the bridge if you don't see one.",
		})
	}

	// Tenants
	if hs.TenantCount == 0 {
		items = append(items, DoctorItem{
			ID: "tenants", Level: "warn",
			Title: "No Cloud API tenants configured",
			Hint:  "Add a tenant with the + New tenant button to unlock Calling tools.",
		})
	} else {
		items = append(items, DoctorItem{
			ID: "tenants", Level: "ok",
			Title: fmt.Sprintf("%d tenant(s) configured, %d active", hs.TenantCount, hs.ActiveTenantCount),
		})
	}

	// Per-tenant credential completeness
	rows, err := db.Query(`SELECT slug, COALESCE(phone_number_id,''), COALESCE(access_token,''), COALESCE(app_secret,''), COALESCE(webhook_verify_token,''), COALESCE(app_id,''), COALESCE(waba_id,''), webhook_subscribed FROM tenants`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var slug, pnid, at, as, wvt, aid, waba string
			var sub int
			if err := rows.Scan(&slug, &pnid, &at, &as, &wvt, &aid, &waba, &sub); err != nil {
				continue
			}
			missing := []string{}
			if pnid == "" {
				missing = append(missing, "phone_number_id")
			}
			if at == "" {
				missing = append(missing, "access_token")
			}
			if as == "" {
				missing = append(missing, "app_secret")
			}
			if wvt == "" {
				missing = append(missing, "webhook_verify_token")
			}
			if len(missing) > 0 {
				items = append(items, DoctorItem{
					ID: "tenant_" + slug, Level: "fail",
					Title:   fmt.Sprintf("Tenant '%s' is missing required fields", slug),
					Message: strings.Join(missing, ", "),
					Hint:    "Open the tenant in the admin panel and fill the missing fields.",
				})
				continue
			}
			if aid == "" || waba == "" {
				items = append(items, DoctorItem{
					ID: "tenant_" + slug + "_app", Level: "warn",
					Title:   fmt.Sprintf("Tenant '%s' has no app_id or waba_id", slug),
					Hint:    "Use 'Probe token' to auto-detect the app_id, and copy the WABA ID from Meta's WhatsApp > Account.",
				})
			}
			if sub == 0 {
				items = append(items, DoctorItem{
					ID: "tenant_" + slug + "_subscribed", Level: "warn",
					Title:   fmt.Sprintf("Tenant '%s' webhook is not subscribed yet", slug),
					Hint:    "Open the tenant in admin and click Subscribe webhook (after starting a tunnel if needed).",
				})
			}
			items = append(items, DoctorItem{
				ID: "tenant_" + slug + "_ok", Level: "ok",
				Title: fmt.Sprintf("Tenant '%s' credentials look complete", slug),
			})
		}
	}

	// Tunnel
	if hs.TunnelAvailable {
		items = append(items, DoctorItem{
			ID: "tunnel", Level: "ok", Title: "Public tunnel detected", Message: hs.TunnelURL,
		})
	} else {
		items = append(items, DoctorItem{
			ID: "tunnel", Level: "warn",
			Title: "No public tunnel detected",
			Hint:  "Inbound Cloud API webhooks need a public URL. Run `docker compose --profile tunnel up` or `cloudflared tunnel --url http://localhost:8080`.",
		})
	}

	return items
}


// adminHTML is the single-page config UI. Vanilla HTML/CSS/JS, no build step.
// Tenants are listed in a table; clicking a row opens an edit drawer.
// Per project rules: no emoji, no icon libraries, inline SVG only.
const adminHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>WhatsApp MCP Admin</title>
<style>
  :root {
    --bg: #0f1115;
    --panel: #161a22;
    --panel2: #1d2230;
    --line: #2a3142;
    --text: #e6e9ef;
    --muted: #9aa3b2;
    --accent: #25d366; /* WhatsApp green */
    --danger: #ff6b6b;
    --warn: #ffb454;
  }
  * { box-sizing: border-box; }
  html, body { margin: 0; padding: 0; height: 100%; background: var(--bg); color: var(--text);
    font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", system-ui, sans-serif; font-size: 14px; }
  header { padding: 16px 24px; border-bottom: 1px solid var(--line); display: flex; align-items: center; gap: 12px; }
  header .logo { width: 28px; height: 28px; }
  header h1 { font-size: 16px; font-weight: 600; margin: 0; }
  header .sub { color: var(--muted); font-size: 12px; margin-left: auto; }
  .banner { background: rgba(255,180,84,0.12); border-bottom: 1px solid var(--warn); color: var(--warn);
    padding: 10px 24px; font-size: 13px; display: none; }
  .banner.show { display: block; }
  main { padding: 24px; max-width: 1200px; margin: 0 auto; }
  .toolbar { display: flex; gap: 8px; margin-bottom: 16px; align-items: center; }
  .toolbar h2 { margin: 0; font-size: 18px; }
  .toolbar .count { color: var(--muted); margin-left: 6px; }
  .btn { background: var(--accent); color: #0a3b1c; border: 0; padding: 8px 14px; border-radius: 6px;
    font-weight: 600; cursor: pointer; font-size: 13px; }
  .btn:hover { filter: brightness(1.05); }
  .btn.secondary { background: var(--panel2); color: var(--text); }
  .btn.danger { background: transparent; color: var(--danger); border: 1px solid var(--danger); }
  .btn.ghost { background: transparent; color: var(--text); border: 1px solid var(--line); }
  .btn:disabled { opacity: 0.5; cursor: not-allowed; }
  table { width: 100%; border-collapse: collapse; background: var(--panel); border-radius: 8px; overflow: hidden; }
  th, td { text-align: left; padding: 10px 12px; border-bottom: 1px solid var(--line); font-size: 13px; }
  th { background: var(--panel2); color: var(--muted); font-weight: 500; }
  tr.row { cursor: pointer; }
  tr.row:hover { background: var(--panel2); }
  .tag { display: inline-block; padding: 2px 8px; border-radius: 999px; font-size: 11px; font-weight: 600; }
  .tag.on { background: rgba(37,211,102,0.15); color: var(--accent); }
  .tag.off { background: rgba(255,107,107,0.12); color: var(--danger); }
  .empty { padding: 48px; text-align: center; color: var(--muted); background: var(--panel); border-radius: 8px; }
  .drawer { position: fixed; top: 0; right: 0; height: 100%; width: 480px; max-width: 100%;
    background: var(--panel); border-left: 1px solid var(--line); transform: translateX(100%);
    transition: transform 0.2s ease; display: flex; flex-direction: column; z-index: 50; }
  .drawer.open { transform: translateX(0); }
  .drawer header { border-bottom: 1px solid var(--line); padding: 16px; display: flex; align-items: center; gap: 12px; }
  .drawer header h3 { margin: 0; font-size: 15px; }
  .drawer .close { background: transparent; color: var(--muted); border: 0; cursor: pointer; font-size: 18px; }
  .drawer .body { padding: 16px; overflow-y: auto; flex: 1; }
  .drawer .footer { padding: 12px 16px; border-top: 1px solid var(--line); display: flex; gap: 8px; justify-content: flex-end; }
  label { display: block; margin-bottom: 12px; }
  label .lbl { display: block; color: var(--muted); font-size: 12px; margin-bottom: 4px; }
  label .hint { color: var(--muted); font-size: 11px; margin-top: 4px; }
  input[type="text"], input[type="password"], textarea, select {
    width: 100%; padding: 8px 10px; background: var(--bg); border: 1px solid var(--line);
    border-radius: 6px; color: var(--text); font-family: inherit; font-size: 13px; }
  input:focus, textarea:focus, select:focus { outline: none; border-color: var(--accent); }
  textarea { resize: vertical; min-height: 60px; }
  .switch { display: flex; align-items: center; gap: 8px; }
  .switch input { width: auto; }
  .toast { position: fixed; bottom: 20px; right: 20px; padding: 10px 16px; border-radius: 8px;
    background: var(--panel2); border: 1px solid var(--line); font-size: 13px; z-index: 100;
    transform: translateY(100px); transition: transform 0.2s; }
  .toast.show { transform: translateY(0); }
  .toast.error { border-color: var(--danger); color: var(--danger); }
  .toast.ok { border-color: var(--accent); color: var(--accent); }
  .url-pill { background: var(--bg); border: 1px solid var(--line); padding: 6px 10px; border-radius: 6px;
    font-family: ui-monospace, "SF Mono", Menlo, monospace; font-size: 12px; word-break: break-all; }
  .grid2 { display: grid; grid-template-columns: 1fr 1fr; gap: 12px; }
  details { margin-top: 16px; }
  details summary { cursor: pointer; color: var(--muted); font-size: 12px; user-select: none; }
  .test-result { margin-top: 8px; padding: 8px 12px; border-radius: 6px; font-size: 12px;
    font-family: ui-monospace, "SF Mono", Menlo, monospace; white-space: pre-wrap; word-break: break-word;
    max-height: 240px; overflow: auto; }
  .test-result.ok { background: rgba(37,211,102,0.1); border: 1px solid var(--accent); color: var(--accent); }
  .test-result.err { background: rgba(255,107,107,0.1); border: 1px solid var(--danger); color: var(--danger); }
  .hlp { color: var(--accent); text-decoration: none; font-size: 11px; margin-left: 6px; }
  .hlp:hover { text-decoration: underline; }
  .wizard { background: linear-gradient(180deg, var(--panel) 0%, var(--panel2) 100%);
    border: 1px solid var(--line); border-radius: 12px; padding: 24px; margin-bottom: 24px; }
  .wizard h3 { margin: 0 0 6px; font-size: 18px; }
  .wizard p { color: var(--muted); margin: 6px 0 16px; font-size: 13px; }
  .wizard ol { margin: 0 0 16px 20px; color: var(--muted); padding: 0; }
  .wizard ol li { margin: 6px 0; }
  .wizard ol li code { background: var(--bg); padding: 1px 6px; border-radius: 4px; }
  .status-row { display: grid; grid-template-columns: repeat(4, 1fr); gap: 12px; margin-bottom: 24px; }
  @media (max-width: 800px) { .status-row { grid-template-columns: repeat(2, 1fr); } }
  .status-card { background: var(--panel); border: 1px solid var(--line); border-radius: 10px; padding: 14px; }
  .status-card .lbl { color: var(--muted); font-size: 11px; text-transform: uppercase; letter-spacing: 0.4px; }
  .status-card .val { font-size: 18px; font-weight: 600; margin-top: 4px; }
  .status-card.ok .dot { color: var(--accent); }
  .status-card.warn .dot { color: var(--warn); }
  .status-card.fail .dot { color: var(--danger); }
  .dot { font-size: 10px; }
  .panel-card { background: var(--panel); border: 1px solid var(--line); border-radius: 10px; padding: 16px; margin-bottom: 16px; }
  .panel-card h3 { margin: 0 0 8px; font-size: 14px; }
  .panel-card .muted { color: var(--muted); font-size: 12px; }
  .qr-wrap { display: flex; align-items: center; gap: 16px; }
  .qr-wrap img { width: 220px; height: 220px; background: white; padding: 8px; border-radius: 8px; }
  .doctor-list { list-style: none; padding: 0; margin: 0; }
  .doctor-list li { padding: 8px 10px; border-radius: 6px; margin-bottom: 6px; background: var(--bg);
    display: flex; gap: 10px; align-items: flex-start; }
  .doctor-list li .lvl { font-size: 10px; font-weight: 700; padding: 2px 6px; border-radius: 4px;
    text-transform: uppercase; flex-shrink: 0; }
  .doctor-list li.ok   .lvl { background: rgba(37,211,102,0.15); color: var(--accent); }
  .doctor-list li.warn .lvl { background: rgba(255,180,84,0.18); color: var(--warn); }
  .doctor-list li.fail .lvl { background: rgba(255,107,107,0.15); color: var(--danger); }
  .doctor-list li .body { flex: 1; }
  .doctor-list li .body .ttl { font-size: 13px; }
  .doctor-list li .body .hint { font-size: 12px; color: var(--muted); margin-top: 2px; }
  .codeblock { background: var(--bg); border: 1px solid var(--line); border-radius: 6px;
    padding: 10px 12px; font-family: ui-monospace, "SF Mono", Menlo, monospace; font-size: 12px;
    white-space: pre-wrap; word-break: break-all; position: relative; }
  .codeblock .copy { position: absolute; top: 6px; right: 6px; background: var(--panel2); color: var(--text);
    border: 1px solid var(--line); border-radius: 4px; font-size: 11px; padding: 2px 8px; cursor: pointer; }
  .ops-stats { display: grid; grid-template-columns: repeat(4, 1fr); gap: 10px; }
  @media (max-width: 800px) { .ops-stats { grid-template-columns: repeat(2, 1fr); } }
  .ops-stat { background: var(--bg); border: 1px solid var(--line); border-radius: 8px; padding: 10px; }
  .ops-stat .num { font-size: 22px; font-weight: 700; }
  .ops-stat .lbl { font-size: 11px; color: var(--muted); text-transform: uppercase; letter-spacing: 0.4px; margin-bottom: 4px; }
  .wallet-row { display: flex; align-items: center; gap: 16px; padding: 12px; border-radius: 8px; background: var(--bg); margin-bottom: 8px; }
  .wallet-row .who { flex: 1; }
  .wallet-row .who .name { font-weight: 600; }
  .wallet-row .who .slug { color: var(--muted); font-size: 11px; }
  .wallet-row .bal { font-size: 22px; font-weight: 700; }
  .wallet-row .bal.low { color: var(--danger); }
  .wallet-row .bal.ok { color: var(--accent); }
  .wallet-row .actions { display: flex; gap: 6px; }
  .bundle-row { display: flex; gap: 8px; margin-top: 8px; }
  .bundle-btn { flex: 1; padding: 14px; text-align: center; border-radius: 8px; border: 1px solid var(--line);
    background: var(--bg); cursor: pointer; color: var(--text); font-family: inherit; }
  .bundle-btn:hover { border-color: var(--accent); }
  .bundle-btn.highlight { border-color: var(--accent); background: rgba(37,211,102,0.08); }
  .bundle-btn .amt { font-size: 20px; font-weight: 700; }
  .bundle-btn .est { font-size: 11px; color: var(--muted); margin-top: 4px; }
  .usage-bar { display: flex; flex-direction: column; gap: 4px; margin-top: 10px; }
  .usage-bar .row { display: flex; justify-content: space-between; font-size: 12px; padding: 4px 0; border-bottom: 1px solid var(--line); }
  .modal-bg { position: fixed; inset: 0; background: rgba(0,0,0,0.6); display: none; align-items: center; justify-content: center; z-index: 60; }
  .modal-bg.show { display: flex; }
  .modal { background: var(--panel); border-radius: 12px; padding: 20px; width: 460px; max-width: 92%; border: 1px solid var(--line); }
  .modal h3 { margin-top: 0; }
</style>
</head>
<body>
<header>
  <svg class="logo" viewBox="0 0 32 32" xmlns="http://www.w3.org/2000/svg">
    <circle cx="16" cy="16" r="14" fill="#25d366"/>
    <path fill="#0a3b1c" d="M22.3 18.4c-.4-.2-2.3-1.1-2.6-1.3s-.6-.2-.9.2-1 1.3-1.2 1.5-.4.3-.8.1c-1.1-.5-2-1-2.9-2.4-.2-.4.2-.4.6-1.3.1-.2 0-.4 0-.5s-.9-2.1-1.2-2.9c-.3-.7-.6-.6-.9-.6h-.7c-.2 0-.6.1-.9.5s-1.1 1.1-1.1 2.6 1.1 3 1.3 3.2c.2.2 2.3 3.5 5.6 4.7 2.1.8 2.9.9 3.9.8.6-.1 1.9-.8 2.2-1.5.3-.7.3-1.3.2-1.5-.1-.1-.4-.2-.6-.4z"/>
  </svg>
  <h1>WhatsApp MCP &mdash; Tenant Configuration</h1>
  <span class="sub" id="version">Cloud API Calling</span>
</header>
<div class="banner" id="defaultCredsBanner">
  Default admin credentials are in use. Set <code>ADMIN_USER</code> and <code>ADMIN_PASS</code> env vars before exposing this bridge.
</div>
<main>
  <div class="status-row" id="statusRow"></div>

  <div class="panel-card" id="qrCard" style="display:none;">
    <h3>Link your personal WhatsApp</h3>
    <p class="muted">Open WhatsApp on your phone &rarr; Settings &rarr; Linked devices &rarr; Link a device. Scan the QR below. It rotates every ~20 seconds &mdash; the image will refresh automatically.</p>
    <div class="qr-wrap">
      <img id="qrImg" alt="WhatsApp QR" src="/admin/api/whatsapp-qr.png?t=0">
      <div class="muted">Once linked, this card disappears and personal-WhatsApp tools light up in the MCP server.</div>
    </div>
  </div>

  <div class="panel-card">
    <h3>Connect Claude Desktop</h3>
    <p class="muted">Auto-wire the MCP entry into Claude Desktop &mdash; safe to re-run (idempotent merge).</p>
    <div id="mcpCmdWrap"></div>
    <details style="margin-top:8px;">
      <summary>Manual: paste this into <code id="mcpPath">claude_desktop_config.json</code></summary>
      <div id="mcpJsonWrap" style="margin-top:8px;"></div>
    </details>
  </div>

  <div class="panel-card" id="opsCard">
    <h3>Operations</h3>
    <p class="muted">Live snapshot. Auto-refreshes every 6 seconds.</p>
    <div id="opsStats" class="ops-stats"></div>
    <h4 style="margin-top:16px; margin-bottom:6px; font-size:13px; color:var(--muted);">Recent webhook events</h4>
    <ul class="doctor-list" id="opsEvents"><li class="ok"><span class="lvl">...</span><div class="body"><div class="ttl">Loading...</div></div></li></ul>
  </div>

  <div class="panel-card" id="walletCard">
    <h3>Wallet &amp; usage</h3>
    <p class="muted">One balance per tenant. Spending is metered per message and per call minute. Top up in bundles &mdash; no monthly commitment.</p>
    <div id="walletList"></div>
  </div>

  <div class="panel-card">
    <h3>Doctor</h3>
    <p class="muted">Live diagnostic checks. Click <strong>Re-run</strong> after fixing anything.</p>
    <button class="btn ghost" id="doctorRunBtn" type="button" style="margin-bottom:10px;">Re-run</button>
    <ul class="doctor-list" id="doctorList"><li class="ok"><span class="lvl">...</span><div class="body"><div class="ttl">Loading...</div></div></li></ul>
  </div>

  <div class="toolbar">
    <h2>Tenants <span class="count" id="tenantCount"></span></h2>
    <div style="margin-left:auto; display:flex; gap:8px;">
      <button class="btn ghost" id="refreshBtn" type="button">Refresh</button>
      <button class="btn" id="addBtn" type="button">+ New tenant</button>
    </div>
  </div>
  <div id="tableWrap"></div>
</main>

<aside class="drawer" id="drawer">
  <header>
    <h3 id="drawerTitle">Edit tenant</h3>
    <button class="close" id="drawerCloseBtn" type="button" aria-label="Close">&times;</button>
  </header>
  <div class="body">
    <form id="tenantForm" onsubmit="return false;">
      <label>
        <span class="lbl">Slug (URL-safe identifier)</span>
        <input type="text" name="slug" required pattern="[a-z0-9][a-z0-9_-]{0,62}" placeholder="acme">
        <span class="hint">Lowercase letters, digits, dashes, underscores. Used in the webhook URL.</span>
      </label>
      <label>
        <span class="lbl">Display name</span>
        <input type="text" name="name" required placeholder="Acme Corp">
      </label>
      <label>
        <span class="lbl">Webhook URL (Meta will POST call events here)</span>
        <div class="url-pill" id="webhookUrl">&mdash;</div>
        <span class="hint">Pasted automatically into Meta when you click <strong>Subscribe webhook</strong> below.</span>
      </label>
      <div class="grid2">
        <label>
          <span class="lbl">Phone Number ID
            <a class="hlp" target="_blank" rel="noopener" href="https://business.facebook.com/wa/manage/phone-numbers">where?</a>
          </span>
          <input type="text" name="phone_number_id" placeholder="123456789012345">
        </label>
        <label>
          <span class="lbl">WABA ID
            <a class="hlp" target="_blank" rel="noopener" href="https://business.facebook.com/settings/whatsapp-business-accounts">where?</a>
          </span>
          <input type="text" name="waba_id" placeholder="123456789012345">
        </label>
      </div>
      <label>
        <span class="lbl">Meta App ID
          <a class="hlp" target="_blank" rel="noopener" href="https://developers.facebook.com/apps/">where?</a>
        </span>
        <input type="text" name="app_id" placeholder="The Meta App that owns the webhook subscriptions">
        <span class="hint">Required so the wizard can subscribe the webhook for you.</span>
      </label>
      <label>
        <span class="lbl">Access Token
          <a class="hlp" target="_blank" rel="noopener" href="https://developers.facebook.com/docs/whatsapp/business-management-api/get-started">where?</a>
          <button type="button" id="probeBtn" class="btn ghost" style="margin-left:8px; font-size:11px; padding:2px 8px;">Probe &amp; auto-fill App ID</button>
        </span>
        <input type="password" name="access_token" autocomplete="new-password" placeholder="EAAG... (leave blank to keep existing)">
        <div id="probeResult" class="hint" style="margin-top:4px;"></div>
      </label>
      <label>
        <span class="lbl">App Secret (HMAC for webhook signature)
          <a class="hlp" target="_blank" rel="noopener" href="https://developers.facebook.com/apps/">where?</a>
        </span>
        <input type="password" name="app_secret" autocomplete="new-password" placeholder="32-char hex (leave blank to keep existing)">
      </label>
      <label>
        <span class="lbl">Webhook Verify Token (any opaque string you choose)</span>
        <input type="password" name="webhook_verify_token" autocomplete="new-password" placeholder="leave blank to auto-generate / keep existing">
        <span class="hint">Mirrored automatically when you click Subscribe webhook.</span>
      </label>
      <div class="grid2">
        <label>
          <span class="lbl">Graph API version</span>
          <input type="text" name="graph_api_version" value="v22.0">
        </label>
        <label>
          <span class="lbl">Business display name</span>
          <input type="text" name="business_display_name" placeholder="Optional">
        </label>
      </div>
      <label class="switch">
        <input type="checkbox" name="is_active" checked>
        <span>Active &mdash; uncheck to pause webhook intake for this tenant</span>
      </label>
      <label>
        <span class="lbl">Notes</span>
        <textarea name="notes" placeholder="Anything you want to remember about this tenant"></textarea>
      </label>
      <details>
        <summary>Test connection (calls Graph API /{phone_number_id})</summary>
        <button class="btn secondary" id="testBtn" type="button" style="margin-top:8px;">Run test</button>
        <div id="testResult"></div>
      </details>
      <details>
        <summary>Subscribe webhook (auto-wires Meta App)</summary>
        <p class="hint" style="margin-top:8px;">Calls Graph API to subscribe <code>calls</code> + <code>messages</code> for this WABA, using the webhook URL above. You no longer need to touch Meta's webhook tab manually.</p>
        <label>
          <span class="lbl">Public callback URL (your tunnel + /webhook/{slug})</span>
          <input type="text" id="callbackUrl" placeholder="https://your-tunnel.example.com/webhook/{slug}">
          <span class="hint">Tip: run <code>docker compose --profile tunnel up</code> to start cloudflared, then paste its <code>https://...trycloudflare.com</code> URL here (plus <code>/webhook/{slug}</code>).</span>
        </label>
        <button class="btn secondary" id="subscribeBtn" type="button" style="margin-top:4px;">Subscribe webhook</button>
        <div id="subscribeResult"></div>
      </details>
      <details>
        <summary>Send test call / permission request</summary>
        <label>
          <span class="lbl">Recipient phone (E.164, no +)</span>
          <input type="text" id="testTo" placeholder="14155551234">
        </label>
        <div style="display:flex; gap:8px;">
          <button class="btn secondary" id="testPermBtn" type="button">Send permission request</button>
          <button class="btn" id="testCallBtn" type="button">Place test call</button>
        </div>
        <div id="callResult"></div>
      </details>
    </form>
  </div>
  <div class="footer">
    <button class="btn danger" id="deleteBtn" type="button" style="margin-right:auto;">Delete</button>
    <button class="btn ghost" id="cancelBtn" type="button">Cancel</button>
    <button class="btn" id="saveBtn" type="button">Save</button>
  </div>
</aside>

<div class="toast" id="toast"></div>

<div class="modal-bg" id="topUpModal">
  <div class="modal">
    <h3 id="topUpTitle">Top up wallet</h3>
    <p class="muted" id="topUpSub">Pick a bundle to add credit to this tenant. Manual credit today &mdash; Stripe / Razorpay integration drops in behind the same flow.</p>
    <div class="bundle-row" id="bundleRow"></div>
    <details style="margin-top:10px;">
      <summary>Custom amount</summary>
      <label style="margin-top:8px;">
        <span class="lbl">Amount (cents)</span>
        <input type="number" id="customAmountCents" min="100" step="100" placeholder="e.g. 5000 for $50">
      </label>
      <button class="btn secondary" id="customTopUpBtn" type="button" style="margin-top:6px;">Top up custom amount</button>
    </details>
    <div id="topUpResult" style="margin-top:10px;"></div>
    <div style="display:flex; justify-content:flex-end; gap:8px; margin-top:14px;">
      <button class="btn ghost" id="closeTopUpBtn" type="button">Close</button>
    </div>
  </div>
</div>

<script>
(function() {
  const API = '/admin/api/tenants';
  const tableWrap = document.getElementById('tableWrap');
  const tenantCount = document.getElementById('tenantCount');
  const drawer = document.getElementById('drawer');
  const drawerTitle = document.getElementById('drawerTitle');
  const form = document.getElementById('tenantForm');
  const slugInput = form.querySelector('[name="slug"]');
  const webhookUrl = document.getElementById('webhookUrl');
  const toast = document.getElementById('toast');
  const deleteBtn = document.getElementById('deleteBtn');
  const banner = document.getElementById('defaultCredsBanner');

  let mode = 'create'; // 'create' | 'edit'
  let editingSlug = null;
  let originalSecrets = {};

  function showToast(msg, kind) {
    toast.textContent = msg;
    toast.className = 'toast show ' + (kind || '');
    setTimeout(() => { toast.className = 'toast'; }, 2400);
  }
  function origin() { return location.origin; }
  function updateWebhookUrl() {
    const slug = slugInput.value.trim() || '{slug}';
    webhookUrl.textContent = origin() + '/webhook/' + slug;
  }
  slugInput.addEventListener('input', updateWebhookUrl);

  function openDrawer(tenant) {
    form.reset();
    originalSecrets = {};
    if (tenant) {
      mode = 'edit';
      editingSlug = tenant.slug;
      drawerTitle.textContent = 'Edit tenant: ' + tenant.slug;
      slugInput.value = tenant.slug;
      slugInput.disabled = true;
      form.elements['name'].value = tenant.name || '';
      form.elements['phone_number_id'].value = tenant.phone_number_id || '';
      form.elements['waba_id'].value = tenant.waba_id || '';
      form.elements['app_id'].value = tenant.app_id || '';
      form.elements['graph_api_version'].value = tenant.graph_api_version || 'v22.0';
      form.elements['business_display_name'].value = tenant.business_display_name || '';
      form.elements['is_active'].checked = !!tenant.is_active;
      form.elements['notes'].value = tenant.notes || '';
      // Show placeholders for secrets we already have, but never echo them
      ['access_token', 'app_secret', 'webhook_verify_token'].forEach(k => {
        if (tenant[k] === '***') {
          form.elements[k].placeholder = '(set; leave blank to keep)';
          originalSecrets[k] = true;
        } else {
          form.elements[k].placeholder = '(not set)';
        }
      });
      deleteBtn.style.display = 'inline-block';
    } else {
      mode = 'create';
      editingSlug = null;
      drawerTitle.textContent = 'New tenant';
      slugInput.disabled = false;
      deleteBtn.style.display = 'none';
    }
    updateWebhookUrl();
    drawer.classList.add('open');
    document.getElementById('testResult').textContent = '';
  }
  function closeDrawer() {
    drawer.classList.remove('open');
  }

  async function load() {
    try {
      const res = await fetch(API);
      if (!res.ok) throw new Error('HTTP ' + res.status);
      const list = await res.json();
      render(list || []);
    } catch (e) {
      tableWrap.innerHTML = '<div class="empty">Failed to load tenants: ' + e.message + '</div>';
    }
  }

  function render(list) {
    tenantCount.textContent = list.length ? '(' + list.length + ')' : '';
    if (!list.length) {
      tableWrap.innerHTML =
        '<div class="wizard">' +
        '<h3>Welcome &mdash; let&rsquo;s get your first WhatsApp Business tenant running.</h3>' +
        '<p>This bridge can talk to multiple WhatsApp Business phone numbers. Each one is a "tenant" with its own credentials and webhook URL.</p>' +
        '<ol>' +
        '<li>Open <a target="_blank" rel="noopener" href="https://developers.facebook.com/apps/">Meta for Developers</a> and pick (or create) the Meta App that owns your WhatsApp Business integration.</li>' +
        '<li>Get a long-lived <strong>Access Token</strong>, the <strong>App ID</strong>, and the <strong>App Secret</strong> from the Meta App settings.</li>' +
        '<li>From <a target="_blank" rel="noopener" href="https://business.facebook.com/wa/manage/phone-numbers">WhatsApp &gt; Phone Numbers</a> copy the <strong>Phone Number ID</strong> and <strong>WABA ID</strong>.</li>' +
        '<li>Click <strong>New tenant</strong> below, paste those 5 values plus a slug, save, then run <strong>Test connection</strong>.</li>' +
        '<li>When green, click <strong>Subscribe webhook</strong> and the wizard wires Meta&apos;s webhook config for you. No more copy-pasting URLs.</li>' +
        '</ol>' +
        '<button class="btn" id="wizardAddBtn" type="button">+ New tenant</button>' +
        '</div>';
      const wb = document.getElementById('wizardAddBtn');
      if (wb) wb.addEventListener('click', () => openDrawer(null));
      return;
    }
    const rows = list.map(t => {
      const active = t.is_active
        ? '<span class="tag on">Active</span>'
        : '<span class="tag off">Inactive</span>';
      const credsOK = (t.access_token === '***') && (t.app_secret === '***') && (t.webhook_verify_token === '***');
      const credsTag = credsOK ? '<span class="tag on">Configured</span>' : '<span class="tag off">Incomplete</span>';
      const webhookTag = t.webhook_subscribed
        ? '<span class="tag on">Subscribed</span>'
        : '<span class="tag off">Not subscribed</span>';
      return '<tr class="row" data-slug="' + t.slug + '">' +
        '<td><strong>' + escapeHtml(t.name) + '</strong><div style="color:var(--muted);font-size:11px;">' + escapeHtml(t.slug) + '</div></td>' +
        '<td>' + escapeHtml(t.phone_number_id || '') + '</td>' +
        '<td>' + escapeHtml(t.graph_api_version || '') + '</td>' +
        '<td>' + credsTag + '</td>' +
        '<td>' + webhookTag + '</td>' +
        '<td>' + active + '</td>' +
        '<td><code style="font-size:11px;">/webhook/' + escapeHtml(t.slug) + '</code></td>' +
        '</tr>';
    }).join('');
    tableWrap.innerHTML = '<table><thead><tr>' +
      '<th>Tenant</th><th>Phone Number ID</th><th>API</th><th>Credentials</th><th>Webhook</th><th>Status</th><th>Path</th>' +
      '</tr></thead><tbody>' + rows + '</tbody></table>';
    tableWrap.querySelectorAll('tr.row').forEach(tr => {
      tr.addEventListener('click', async () => {
        const slug = tr.getAttribute('data-slug');
        const res = await fetch(API + '/' + encodeURIComponent(slug));
        if (!res.ok) { showToast('Failed to load tenant', 'error'); return; }
        const t = await res.json();
        openDrawer(t);
      });
    });
  }

  function escapeHtml(s) {
    return String(s == null ? '' : s).replace(/[&<>"']/g, c => ({
      '&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'
    }[c]));
  }

  function collect() {
    const fd = new FormData(form);
    return {
      slug: fd.get('slug'),
      name: fd.get('name'),
      phone_number_id: fd.get('phone_number_id') || '',
      waba_id: fd.get('waba_id') || '',
      app_id: fd.get('app_id') || '',
      access_token: fd.get('access_token') || '',
      app_secret: fd.get('app_secret') || '',
      webhook_verify_token: fd.get('webhook_verify_token') || '',
      graph_api_version: fd.get('graph_api_version') || 'v22.0',
      business_display_name: fd.get('business_display_name') || '',
      is_active: !!fd.get('is_active'),
      notes: fd.get('notes') || ''
    };
  }

  document.getElementById('addBtn').addEventListener('click', () => openDrawer(null));
  document.getElementById('refreshBtn').addEventListener('click', load);
  document.getElementById('drawerCloseBtn').addEventListener('click', closeDrawer);
  document.getElementById('cancelBtn').addEventListener('click', closeDrawer);

  document.getElementById('saveBtn').addEventListener('click', async () => {
    const payload = collect();
    if (!payload.slug || !payload.name) { showToast('Slug and name are required', 'error'); return; }
    let url = API, method = 'POST';
    if (mode === 'edit') {
      url = API + '/' + encodeURIComponent(editingSlug);
      method = 'PUT';
    }
    try {
      const res = await fetch(url, {
        method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(payload)
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok) throw new Error(data.error || ('HTTP ' + res.status));
      showToast('Saved', 'ok');
      closeDrawer();
      load();
    } catch (e) {
      showToast(e.message, 'error');
    }
  });

  deleteBtn.addEventListener('click', async () => {
    if (!editingSlug) return;
    if (!confirm('Delete tenant "' + editingSlug + '"? Calls and events stay in the DB but become orphaned.')) return;
    try {
      const res = await fetch(API + '/' + encodeURIComponent(editingSlug), { method: 'DELETE' });
      if (!res.ok && res.status !== 204) throw new Error('HTTP ' + res.status);
      showToast('Deleted', 'ok');
      closeDrawer();
      load();
    } catch (e) {
      showToast(e.message, 'error');
    }
  });

  document.getElementById('testBtn').addEventListener('click', async () => {
    if (mode !== 'edit') {
      showToast('Save the tenant first, then run test', 'error');
      return;
    }
    const result = document.getElementById('testResult');
    result.textContent = 'Testing...';
    result.className = 'test-result';
    try {
      const res = await fetch(API + '/' + encodeURIComponent(editingSlug) + '/test', { method: 'POST' });
      const data = await res.json();
      result.className = 'test-result ' + (data.ok ? 'ok' : 'err');
      result.textContent = JSON.stringify(data, null, 2);
    } catch (e) {
      result.className = 'test-result err';
      result.textContent = e.message;
    }
  });

  document.getElementById('subscribeBtn').addEventListener('click', async () => {
    if (mode !== 'edit') {
      showToast('Save the tenant first, then subscribe', 'error');
      return;
    }
    const callbackUrl = document.getElementById('callbackUrl').value.trim()
      || (location.origin + '/webhook/' + editingSlug);
    const result = document.getElementById('subscribeResult');
    result.textContent = 'Subscribing...';
    result.className = 'test-result';
    try {
      const res = await fetch(API + '/' + encodeURIComponent(editingSlug) + '/subscribe-webhook', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ callback_url: callbackUrl })
      });
      const data = await res.json();
      result.className = 'test-result ' + (data.ok ? 'ok' : 'err');
      result.textContent = JSON.stringify(data, null, 2);
      if (data.ok) { showToast('Webhook subscribed', 'ok'); load(); }
    } catch (e) {
      result.className = 'test-result err';
      result.textContent = e.message;
    }
  });

  async function postTenantAction(action, payload) {
    if (mode !== 'edit') {
      showToast('Save the tenant first', 'error');
      return null;
    }
    const res = await fetch(API + '/' + encodeURIComponent(editingSlug) + '/' + action, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload || {})
    });
    return res.json();
  }

  document.getElementById('testPermBtn').addEventListener('click', async () => {
    const to = document.getElementById('testTo').value.trim();
    if (!to) { showToast('Recipient phone required', 'error'); return; }
    const result = document.getElementById('callResult');
    result.textContent = 'Sending permission request...';
    result.className = 'test-result';
    try {
      const data = await postTenantAction('send-permission-request', { to });
      result.className = 'test-result ' + (data && data.ok ? 'ok' : 'err');
      result.textContent = JSON.stringify(data, null, 2);
    } catch (e) {
      result.className = 'test-result err';
      result.textContent = e.message;
    }
  });

  document.getElementById('testCallBtn').addEventListener('click', async () => {
    const to = document.getElementById('testTo').value.trim();
    if (!to) { showToast('Recipient phone required', 'error'); return; }
    if (!confirm('Place a real WhatsApp call to +' + to + '? Standard Calling API charges apply.')) return;
    const result = document.getElementById('callResult');
    result.textContent = 'Placing call...';
    result.className = 'test-result';
    try {
      const data = await postTenantAction('test-call', { to });
      result.className = 'test-result ' + (data && data.ok ? 'ok' : 'err');
      result.textContent = JSON.stringify(data, null, 2);
    } catch (e) {
      result.className = 'test-result err';
      result.textContent = e.message;
    }
  });

  // Surface the default-credentials warning by querying _meta.
  fetch('/admin/api/_meta').then(r => r.ok ? r.json() : null).then(meta => {
    if (meta && meta.using_default_credentials) {
      banner.classList.add('show');
    }
  }).catch(() => {});

  // If cloudflared tunnel is running, prefill the callback URL field.
  fetch('/admin/api/tunnel-url').then(r => r.ok ? r.json() : null).then(t => {
    if (t && t.available && t.url) {
      const cb = document.getElementById('callbackUrl');
      if (cb && !cb.value && editingSlug) cb.value = t.url + '/webhook/' + editingSlug;
    }
  }).catch(() => {});

  // ---------- Probe token (auto-fill app_id from access token) ----------
  document.getElementById('probeBtn').addEventListener('click', async (ev) => {
    ev.preventDefault();
    if (mode !== 'edit') { showToast('Save the tenant first, then probe', 'error'); return; }
    const target = document.getElementById('probeResult');
    target.textContent = 'Probing token...';
    const tokenVal = form.elements['access_token'].value.trim();
    try {
      const res = await fetch(API + '/' + encodeURIComponent(editingSlug) + '/probe-token', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(tokenVal ? { access_token: tokenVal } : {}),
      });
      const data = await res.json();
      if (data.ok) {
        if (data.app_id) {
          form.elements['app_id'].value = data.app_id;
          target.innerHTML = 'App ID detected: <code>' + data.app_id + '</code>' + (data.updated ? ' (saved)' : '');
        } else {
          target.textContent = 'Token is valid but did not return an app_id.';
        }
      } else {
        target.textContent = (data.message || 'Probe failed') + '.';
      }
    } catch (e) {
      target.textContent = e.message;
    }
  });

  // ---------- Status row + QR refresh ----------
  function statusCard(label, value, kind) {
    return '<div class="status-card ' + kind + '"><div class="lbl">' + escapeHtml(label) + '</div><div class="val">' + escapeHtml(value) + '</div></div>';
  }
  async function refreshStatus() {
    try {
      const res = await fetch('/admin/api/health');
      if (!res.ok) return;
      const h = await res.json();
      const sr = document.getElementById('statusRow');
      const waKind = h.whatsapp_logged_in ? 'ok' : 'warn';
      const waVal = h.whatsapp_logged_in ? 'Linked' : (h.whatsapp_has_qr ? 'Awaiting scan' : 'Not linked');
      const tenantsKind = h.tenant_count > 0 ? 'ok' : 'warn';
      const subKind = h.webhook_subscribed_count > 0 ? 'ok' : 'warn';
      const tunnelKind = h.tunnel_available ? 'ok' : 'warn';
      const tunnelVal = h.tunnel_available ? (h.tunnel_url || 'Up') : 'Not running';
      sr.innerHTML =
        statusCard('Personal WhatsApp', waVal, waKind) +
        statusCard('Tenants', (h.active_tenant_count || 0) + ' / ' + (h.tenant_count || 0) + ' active', tenantsKind) +
        statusCard('Webhooks subscribed', String(h.webhook_subscribed_count || 0), subKind) +
        statusCard('Public tunnel', tunnelVal, tunnelKind);
      const qrCard = document.getElementById('qrCard');
      qrCard.style.display = (!h.whatsapp_logged_in && h.whatsapp_has_qr) ? 'block' : 'none';
    } catch (e) {}
  }
  setInterval(() => {
    const img = document.getElementById('qrImg');
    if (img && document.getElementById('qrCard').style.display !== 'none') {
      img.src = '/admin/api/whatsapp-qr.png?t=' + Date.now();
    }
  }, 4000);
  setInterval(refreshStatus, 6000);

  // ---------- Doctor ----------
  async function refreshDoctor() {
    try {
      const res = await fetch('/admin/api/doctor');
      if (!res.ok) return;
      const items = await res.json();
      const list = document.getElementById('doctorList');
      if (!items || !items.length) {
        list.innerHTML = '<li class="ok"><span class="lvl">OK</span><div class="body"><div class="ttl">All checks passed</div></div></li>';
        return;
      }
      list.innerHTML = items.map(it => {
        const lvl = (it.level || 'warn').toLowerCase();
        const hint = it.hint ? '<div class="hint">' + escapeHtml(it.hint) + '</div>' : '';
        const msg  = it.message ? '<div class="hint">' + escapeHtml(it.message) + '</div>' : '';
        return '<li class="' + lvl + '"><span class="lvl">' + lvl + '</span>' +
          '<div class="body"><div class="ttl">' + escapeHtml(it.title) + '</div>' + msg + hint + '</div></li>';
      }).join('');
    } catch (e) {}
  }
  document.getElementById('doctorRunBtn').addEventListener('click', refreshDoctor);

  // ---------- MCP snippet (copy-pasteable) ----------
  function copyHandler(ev) {
    const text = ev.currentTarget.getAttribute('data-copy') || '';
    if (navigator.clipboard) {
      navigator.clipboard.writeText(text).then(() => showToast('Copied', 'ok'), () => showToast('Copy failed', 'error'));
    } else {
      const ta = document.createElement('textarea');
      ta.value = text; document.body.appendChild(ta);
      ta.select(); document.execCommand('copy'); document.body.removeChild(ta);
      showToast('Copied', 'ok');
    }
  }
  async function refreshMCPSnippet() {
    try {
      const res = await fetch('/admin/api/mcp-snippet');
      if (!res.ok) return;
      const s = await res.json();
      if (s.client_path_macos) document.getElementById('mcpPath').textContent = s.client_path_macos;
      const json = JSON.stringify(s.json_config, null, 2);
      const cmdWrap = document.getElementById('mcpCmdWrap');
      const jsonWrap = document.getElementById('mcpJsonWrap');
      cmdWrap.innerHTML = '<div class="codeblock"><button class="copy" type="button" data-copy="' + escapeHtml(s.command || '') + '">Copy</button>' + escapeHtml(s.command || '') + '</div>';
      jsonWrap.innerHTML = '<div class="codeblock"><button class="copy" type="button" data-copy="' + escapeHtml(json) + '">Copy</button>' + escapeHtml(json) + '</div>';
      cmdWrap.querySelectorAll('button.copy').forEach(b => b.addEventListener('click', copyHandler));
      jsonWrap.querySelectorAll('button.copy').forEach(b => b.addEventListener('click', copyHandler));
    } catch (e) {}
  }

  // ---------- Operations dashboard ----------
  async function refreshOps() {
    try {
      const res = await fetch('/admin/api/ops');
      if (!res.ok) return;
      const o = await res.json();
      document.getElementById('opsStats').innerHTML =
        '<div class="ops-stat"><div class="lbl">Active calls</div><div class="num">' + (o.active_calls || 0) + '</div></div>' +
        '<div class="ops-stat"><div class="lbl">Calls today</div><div class="num">' + (o.calls_today || 0) + '</div></div>' +
        '<div class="ops-stat"><div class="lbl">Minutes today</div><div class="num">' + (o.minutes_today || 0).toFixed(1) + '</div></div>' +
        '<div class="ops-stat"><div class="lbl">Cost today</div><div class="num">' + escapeHtml(o.cost_today_display || '$0.00') + '</div></div>';
      const events = o.recent_events || [];
      const eventsList = document.getElementById('opsEvents');
      if (!events.length) {
        eventsList.innerHTML = '<li class="ok"><span class="lvl">idle</span><div class="body"><div class="ttl">No webhook events yet</div><div class="hint">Place or receive a call to see them stream here.</div></div></li>';
        return;
      }
      eventsList.innerHTML = events.map(e => {
        const kind = (e.event_type === 'terminate' || e.event_type === 'connect') ? 'ok' :
                     (e.event_type === 'permission_update') ? 'warn' : 'ok';
        return '<li class="' + kind + '"><span class="lvl">' + escapeHtml(e.event_type || '?') + '</span>' +
          '<div class="body"><div class="ttl">' + escapeHtml(e.tenant_slug || '(no tenant)') +
          ' &middot; ' + escapeHtml(e.call_id || '') + (e.status ? ' &middot; ' + escapeHtml(e.status) : '') + '</div>' +
          '<div class="hint">' + escapeHtml(e.received_at || '') + '</div></div></li>';
      }).join('');
    } catch (e) {}
  }
  setInterval(refreshOps, 6000);

  // ---------- Wallet card (per-tenant) ----------
  function balanceClass(cents) {
    if (cents <= 0) return 'low';
    if (cents < 500) return 'low';
    return 'ok';
  }
  function fmtMoney(cents) {
    const sign = cents < 0 ? '-' : '';
    const c = Math.abs(cents | 0);
    return sign + '$' + (Math.floor(c / 100)) + '.' + ('0' + (c % 100)).slice(-2);
  }
  let topUpTargetSlug = '';
  let cachedBundles = null;
  async function fetchBundles() {
    if (cachedBundles) return cachedBundles;
    try {
      const res = await fetch('/admin/api/rate-card');
      if (!res.ok) return [];
      const data = await res.json();
      cachedBundles = (data.parsed && data.parsed.bundles) || [];
      return cachedBundles;
    } catch (e) { return []; }
  }
  async function refreshWallets() {
    try {
      const res = await fetch('/admin/api/tenants');
      if (!res.ok) return;
      const tenants = await res.json() || [];
      if (!tenants.length) {
        document.getElementById('walletList').innerHTML =
          '<div class="muted">No tenants yet &mdash; add one above to start tracking wallet balances.</div>';
        return;
      }
      const cards = [];
      for (const t of tenants) {
        const walletRes = await fetch(API + '/' + encodeURIComponent(t.slug) + '/wallet');
        let snap = { balance_cents: 0, balance_display: '$0.00', usage_today: [], usage_30d: [] };
        if (walletRes.ok) snap = await walletRes.json();
        const cls = balanceClass(snap.balance_cents || 0);
        const todayCost = (snap.usage_today || []).reduce((acc, u) => acc + (u.cost_cents || 0), 0);
        const monthCost = (snap.usage_30d || []).reduce((acc, u) => acc + (u.cost_cents || 0), 0);
        cards.push(
          '<div class="wallet-row">' +
          '<div class="who"><div class="name">' + escapeHtml(t.name || t.slug) + '</div>' +
          '<div class="slug">' + escapeHtml(t.slug) + ' &middot; today: ' + fmtMoney(todayCost) + ' &middot; 30d: ' + fmtMoney(monthCost) + '</div></div>' +
          '<div class="bal ' + cls + '">' + escapeHtml(snap.balance_display || '$0.00') + '</div>' +
          '<div class="actions"><button class="btn" data-slug="' + escapeHtml(t.slug) + '" type="button">Top up</button></div>' +
          '</div>'
        );
      }
      document.getElementById('walletList').innerHTML = cards.join('');
      document.querySelectorAll('#walletList button[data-slug]').forEach(b => {
        b.addEventListener('click', () => openTopUp(b.getAttribute('data-slug')));
      });
    } catch (e) {}
  }
  async function openTopUp(slug) {
    topUpTargetSlug = slug;
    document.getElementById('topUpTitle').textContent = 'Top up wallet: ' + slug;
    const bundles = await fetchBundles();
    const row = document.getElementById('bundleRow');
    if (!bundles.length) {
      row.innerHTML = '<div class="muted">No bundles configured. Edit the rate card under /admin/api/rate-card.</div>';
    } else {
      // Compute coverage estimate per bundle: $X ≈ messages or call minutes
      let coverage = {};
      try {
        const wRes = await fetch(API + '/' + encodeURIComponent(slug) + '/wallet');
        const wData = await wRes.json();
        // Re-query rate-card to compute coverage per bundle amount
        const rcRes = await fetch('/admin/api/rate-card');
        const rcData = await rcRes.json();
        const rc = rcData && rcData.parsed;
        if (rc) {
          const items = rc.items || {};
          const fee = (items.platform_fee_percent || 0) / 100;
          row.innerHTML = bundles.map(b => {
            const lines = [];
            for (const k of ['whatsapp_text_message','whatsapp_call_minute','openai_realtime_minute']) {
              if (items[k] && items[k].unit_cost_cents) {
                const eff = items[k].unit_cost_cents * (1 + fee);
                const n = Math.floor((b.amount_cents || 0) / eff);
                const label = k.replace('whatsapp_','').replace('openai_','AI ').replace('_',' ');
                lines.push(n.toLocaleString() + ' ' + label);
              }
            }
            return '<button class="bundle-btn ' + (b.highlight ? 'highlight' : '') + '" type="button" data-cents="' + (b.amount_cents || 0) + '">' +
              '<div class="amt">' + escapeHtml(b.label || ('$' + ((b.amount_cents||0)/100))) + '</div>' +
              '<div class="est">' + lines.slice(0,3).join('<br>') + '</div></button>';
          }).join('');
        } else {
          row.innerHTML = bundles.map(b =>
            '<button class="bundle-btn ' + (b.highlight ? 'highlight' : '') + '" type="button" data-cents="' + (b.amount_cents || 0) + '">' +
            '<div class="amt">' + escapeHtml(b.label || '') + '</div></button>').join('');
        }
        row.querySelectorAll('button[data-cents]').forEach(b => b.addEventListener('click', () => doTopUp(parseInt(b.getAttribute('data-cents'), 10))));
      } catch (e) {}
    }
    document.getElementById('topUpResult').innerHTML = '';
    document.getElementById('topUpModal').classList.add('show');
  }
  async function doTopUp(amountCents) {
    if (!topUpTargetSlug || amountCents <= 0) return;
    const result = document.getElementById('topUpResult');
    result.textContent = 'Processing...';
    try {
      const res = await fetch(API + '/' + encodeURIComponent(topUpTargetSlug) + '/wallet/top-up', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ amount_cents: amountCents, memo: 'Manual admin top-up' })
      });
      const data = await res.json();
      if (data.ok) {
        result.innerHTML = '<div class="test-result ok">New balance: <strong>' + escapeHtml(data.balance_display) + '</strong></div>';
        refreshWallets();
        showToast('Topped up', 'ok');
      } else {
        result.innerHTML = '<div class="test-result err">' + escapeHtml(data.message || 'Failed') + '</div>';
      }
    } catch (e) {
      result.innerHTML = '<div class="test-result err">' + escapeHtml(e.message) + '</div>';
    }
  }
  document.getElementById('customTopUpBtn').addEventListener('click', () => {
    const v = parseInt(document.getElementById('customAmountCents').value, 10);
    if (!v || v <= 0) { showToast('Enter a positive amount in cents', 'error'); return; }
    doTopUp(v);
  });
  document.getElementById('closeTopUpBtn').addEventListener('click', () => {
    document.getElementById('topUpModal').classList.remove('show');
  });
  document.getElementById('topUpModal').addEventListener('click', (ev) => {
    if (ev.target.id === 'topUpModal') document.getElementById('topUpModal').classList.remove('show');
  });
  setInterval(refreshWallets, 30000);

  refreshStatus();
  refreshDoctor();
  refreshMCPSnippet();
  refreshOps();
  refreshWallets();

  load();
})();
</script>
</body>
</html>
`
