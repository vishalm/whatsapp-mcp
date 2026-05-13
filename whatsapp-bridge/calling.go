package main

// Cloud API Calling support for the WhatsApp bridge — multi-tenant edition.
//
// This file is additive and does NOT touch whatsmeow. It runs alongside the
// personal-WhatsApp bridge and provides:
//   1. A SQLite-backed tenants table for per-WABA configuration.
//   2. /webhook/{slug} endpoints with per-tenant HMAC verification.
//   3. /admin/api/tenants CRUD endpoints used by the config page (admin.go).
//   4. /api/calls and /api/call_permissions read-only endpoints used by the
//      Python MCP server.
//
// Outbound Graph API calls (initiate/accept/reject/terminate/permissions/
// settings) are made from the Python MCP server, not from this Go process.

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
)

const defaultGraphAPIVersion = "v22.0"

// Tenant is the persisted configuration for one Cloud API phone number.
type Tenant struct {
	ID                  int64  `json:"id"`
	Slug                string `json:"slug"`
	Name                string `json:"name"`
	PhoneNumberID       string `json:"phone_number_id"`
	WABAID              string `json:"waba_id"`
	AppID               string `json:"app_id"`
	AccessToken         string `json:"access_token,omitempty"`
	AppSecret           string `json:"app_secret,omitempty"`
	WebhookVerifyToken  string `json:"webhook_verify_token,omitempty"`
	GraphAPIVersion     string `json:"graph_api_version"`
	BusinessDisplayName string `json:"business_display_name"`
	IsActive            bool   `json:"is_active"`
	WebhookSubscribed   bool   `json:"webhook_subscribed"`
	Notes               string `json:"notes"`
	CreatedAt           string `json:"created_at,omitempty"`
	UpdatedAt           string `json:"updated_at,omitempty"`
}

// Redacted returns a copy with secrets replaced by placeholder markers so the
// admin API can return tenant rows without leaking access tokens.
func (t Tenant) Redacted() Tenant {
	out := t
	if out.AccessToken != "" {
		out.AccessToken = "***"
	}
	if out.AppSecret != "" {
		out.AppSecret = "***"
	}
	if out.WebhookVerifyToken != "" {
		out.WebhookVerifyToken = "***"
	}
	return out
}

var slugRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

func (t Tenant) Validate() error {
	if !slugRE.MatchString(t.Slug) {
		return fmt.Errorf("slug must match %s", slugRE.String())
	}
	if strings.TrimSpace(t.Name) == "" {
		return fmt.Errorf("name is required")
	}
	if t.GraphAPIVersion == "" {
		return fmt.Errorf("graph_api_version is required")
	}
	return nil
}

// EnsureCallingSchema creates / migrates the SQLite tables for the Calling
// feature. Idempotent — safe to call on every boot.
func EnsureCallingSchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS tenants (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			slug TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			phone_number_id TEXT,
			waba_id TEXT,
			app_id TEXT,
			access_token TEXT,
			app_secret TEXT,
			webhook_verify_token TEXT,
			graph_api_version TEXT NOT NULL DEFAULT '` + defaultGraphAPIVersion + `',
			business_display_name TEXT,
			is_active INTEGER NOT NULL DEFAULT 1,
			webhook_subscribed INTEGER NOT NULL DEFAULT 0,
			notes TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		);

		CREATE TABLE IF NOT EXISTS calls (
			call_id TEXT PRIMARY KEY,
			tenant_id INTEGER,
			direction TEXT,
			status TEXT,
			from_phone TEXT,
			to_phone TEXT,
			phone_number_id TEXT,
			started_at TIMESTAMP,
			connected_at TIMESTAMP,
			terminated_at TIMESTAMP,
			duration_seconds INTEGER,
			sdp_type TEXT,
			sdp_body TEXT,
			error_code TEXT,
			error_title TEXT,
			error_detail TEXT,
			biz_opaque_callback_data TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (tenant_id) REFERENCES tenants(id)
		);
		CREATE INDEX IF NOT EXISTS idx_calls_tenant_id ON calls(tenant_id);
		CREATE INDEX IF NOT EXISTS idx_calls_updated_at ON calls(updated_at);

		CREATE TABLE IF NOT EXISTS call_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			tenant_id INTEGER,
			call_id TEXT,
			event_type TEXT,
			status TEXT,
			payload_json TEXT,
			received_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (tenant_id) REFERENCES tenants(id)
		);
		CREATE INDEX IF NOT EXISTS idx_call_events_call_id ON call_events(call_id);
		CREATE INDEX IF NOT EXISTS idx_call_events_tenant_id ON call_events(tenant_id);
		CREATE INDEX IF NOT EXISTS idx_call_events_received_at ON call_events(received_at);

		CREATE TABLE IF NOT EXISTS call_permissions (
			tenant_id INTEGER NOT NULL,
			wa_id TEXT NOT NULL,
			status TEXT,
			expiration_timestamp TIMESTAMP,
			last_updated TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			raw_payload TEXT,
			PRIMARY KEY (tenant_id, wa_id),
			FOREIGN KEY (tenant_id) REFERENCES tenants(id)
		);
	`)
	if err != nil {
		return err
	}

	// Best-effort migrations from earlier schema revisions. If a column or
	// table already exists, the ALTER fails harmlessly and we ignore the error.
	for _, alter := range []string{
		`ALTER TABLE calls ADD COLUMN tenant_id INTEGER`,
		`ALTER TABLE call_events ADD COLUMN tenant_id INTEGER`,
		`ALTER TABLE tenants ADD COLUMN app_id TEXT`,
		`ALTER TABLE tenants ADD COLUMN webhook_subscribed INTEGER NOT NULL DEFAULT 0`,
	} {
		_, _ = db.Exec(alter)
	}
	return nil
}

// SeedDefaultTenantFromEnv creates a tenant called "default" from the legacy
// env vars (WHATSAPP_PHONE_NUMBER_ID, WHATSAPP_ACCESS_TOKEN, etc.) when the
// tenants table is empty. Lets single-tenant installs upgrade with zero touch.
func SeedDefaultTenantFromEnv(db *sql.DB) error {
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM tenants").Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	phoneNumberID := os.Getenv("WHATSAPP_PHONE_NUMBER_ID")
	accessToken := os.Getenv("WHATSAPP_ACCESS_TOKEN")
	appSecret := os.Getenv("WHATSAPP_APP_SECRET")
	verifyToken := os.Getenv("WHATSAPP_WEBHOOK_VERIFY_TOKEN")
	graphVersion := os.Getenv("WHATSAPP_GRAPH_API_VERSION")
	if graphVersion == "" {
		graphVersion = defaultGraphAPIVersion
	}
	// Only seed if we have at least one meaningful value, otherwise leave the
	// table empty so the admin UI can prompt the user to add a tenant.
	if phoneNumberID == "" && accessToken == "" && appSecret == "" && verifyToken == "" {
		return nil
	}
	appID := os.Getenv("WHATSAPP_APP_ID")
	wabaID := os.Getenv("WHATSAPP_WABA_ID")
	_, err := db.Exec(`
		INSERT INTO tenants (slug, name, phone_number_id, waba_id, app_id, access_token, app_secret, webhook_verify_token, graph_api_version, is_active)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1)
	`, "default", "Default (from environment)", phoneNumberID, wabaID, appID, accessToken, appSecret, verifyToken, graphVersion)
	if err == nil {
		fmt.Println("calling: seeded 'default' tenant from environment variables")
	}
	return err
}

const tenantSelectCols = `id, slug, name, COALESCE(phone_number_id,''), COALESCE(waba_id,''),
	COALESCE(app_id,''), COALESCE(access_token,''), COALESCE(app_secret,''),
	COALESCE(webhook_verify_token,''), graph_api_version,
	COALESCE(business_display_name,''), is_active, COALESCE(webhook_subscribed,0),
	COALESCE(notes,''), COALESCE(CAST(created_at AS TEXT),''),
	COALESCE(CAST(updated_at AS TEXT),'')`

func scanTenant(row interface {
	Scan(dest ...interface{}) error
}) (Tenant, error) {
	var t Tenant
	var active, subscribed int
	err := row.Scan(&t.ID, &t.Slug, &t.Name, &t.PhoneNumberID, &t.WABAID, &t.AppID,
		&t.AccessToken, &t.AppSecret, &t.WebhookVerifyToken, &t.GraphAPIVersion,
		&t.BusinessDisplayName, &active, &subscribed, &t.Notes, &t.CreatedAt, &t.UpdatedAt)
	t.IsActive = active == 1
	t.WebhookSubscribed = subscribed == 1
	return t, err
}

// LookupTenantBySlug returns the tenant with the given slug, or nil if not found.
func LookupTenantBySlug(db *sql.DB, slug string) (*Tenant, error) {
	row := db.QueryRow(`SELECT `+tenantSelectCols+` FROM tenants WHERE slug = ?`, slug)
	t, err := scanTenant(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &t, nil
}

func listTenants(db *sql.DB) ([]Tenant, error) {
	rows, err := db.Query(`SELECT ` + tenantSelectCols + ` FROM tenants ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Tenant
	for rows.Next() {
		t, err := scanTenant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

func upsertTenant(db *sql.DB, t Tenant) (Tenant, error) {
	if err := t.Validate(); err != nil {
		return Tenant{}, err
	}
	existing, err := LookupTenantBySlug(db, t.Slug)
	if err != nil {
		return Tenant{}, err
	}
	active := 0
	if t.IsActive {
		active = 1
	}
	if existing == nil {
		// INSERT. Auto-generate webhook_verify_token if blank so the user
		// has one less secret to invent.
		if strings.TrimSpace(t.WebhookVerifyToken) == "" {
			t.WebhookVerifyToken = generateVerifyToken()
		}
		res, err := db.Exec(`
			INSERT INTO tenants (slug, name, phone_number_id, waba_id, app_id, access_token, app_secret,
				webhook_verify_token, graph_api_version, business_display_name, is_active, notes)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, t.Slug, t.Name, t.PhoneNumberID, t.WABAID, t.AppID, t.AccessToken, t.AppSecret,
			t.WebhookVerifyToken, t.GraphAPIVersion, t.BusinessDisplayName, active, t.Notes)
		if err != nil {
			return Tenant{}, err
		}
		id, _ := res.LastInsertId()
		t.ID = id
		return t, nil
	}
	// UPDATE — preserve secrets if blank string is supplied, since admin UI sends "***" for redacted
	mergedAccessToken := t.AccessToken
	if mergedAccessToken == "" || mergedAccessToken == "***" {
		mergedAccessToken = existing.AccessToken
	}
	mergedAppSecret := t.AppSecret
	if mergedAppSecret == "" || mergedAppSecret == "***" {
		mergedAppSecret = existing.AppSecret
	}
	mergedVerifyToken := t.WebhookVerifyToken
	if mergedVerifyToken == "" || mergedVerifyToken == "***" {
		mergedVerifyToken = existing.WebhookVerifyToken
	}
	_, err = db.Exec(`
		UPDATE tenants SET name = ?, phone_number_id = ?, waba_id = ?, app_id = ?, access_token = ?,
			app_secret = ?, webhook_verify_token = ?, graph_api_version = ?,
			business_display_name = ?, is_active = ?, notes = ?, updated_at = CURRENT_TIMESTAMP
		WHERE slug = ?
	`, t.Name, t.PhoneNumberID, t.WABAID, t.AppID, mergedAccessToken, mergedAppSecret,
		mergedVerifyToken, t.GraphAPIVersion, t.BusinessDisplayName, active, t.Notes, t.Slug)
	if err != nil {
		return Tenant{}, err
	}
	t.ID = existing.ID
	t.AccessToken = mergedAccessToken
	t.AppSecret = mergedAppSecret
	t.WebhookVerifyToken = mergedVerifyToken
	t.WebhookSubscribed = existing.WebhookSubscribed
	return t, nil
}

// markWebhookSubscribed flips the subscribed flag for a tenant.
func markWebhookSubscribed(db *sql.DB, slug string, subscribed bool) error {
	v := 0
	if subscribed {
		v = 1
	}
	_, err := db.Exec(`UPDATE tenants SET webhook_subscribed = ?, updated_at = CURRENT_TIMESTAMP WHERE slug = ?`, v, slug)
	return err
}

func deleteTenant(db *sql.DB, slug string) error {
	_, err := db.Exec("DELETE FROM tenants WHERE slug = ?", slug)
	return err
}

// verifyHubSignature returns true if X-Hub-Signature-256 = HMAC-SHA256(appSecret, body).
func verifyHubSignature(appSecret string, body []byte, signatureHeader string) bool {
	if appSecret == "" || signatureHeader == "" {
		return false
	}
	const prefix = "sha256="
	if !strings.HasPrefix(signatureHeader, prefix) {
		return false
	}
	expected, err := hex.DecodeString(signatureHeader[len(prefix):])
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(appSecret))
	mac.Write(body)
	return hmac.Equal(expected, mac.Sum(nil))
}

// ---------- Webhook payload types ----------

type CallWebhookPayload struct {
	Object string `json:"object"`
	Entry  []struct {
		ID      string `json:"id"`
		Changes []struct {
			Field string          `json:"field"`
			Value json.RawMessage `json:"value"`
		} `json:"changes"`
	} `json:"entry"`
}

type callItem struct {
	ID        string `json:"id"`
	To        string `json:"to"`
	From      string `json:"from"`
	Event     string `json:"event"`
	Direction string `json:"direction"`
	Status    string `json:"status"`
	Timestamp string `json:"timestamp"`
	StartTime string `json:"start_time"`
	EndTime   string `json:"end_time"`
	Duration  int64  `json:"duration"`
	Session   struct {
		SdpType string `json:"sdp_type"`
		SDP     string `json:"sdp"`
	} `json:"session"`
	BizOpaqueCallbackData string `json:"biz_opaque_callback_data"`
	Errors                []struct {
		Code      int    `json:"code"`
		Title     string `json:"title"`
		Message   string `json:"message"`
		ErrorData struct {
			Details string `json:"details"`
		} `json:"error_data"`
	} `json:"errors"`
}

type callValue struct {
	MessagingProduct string `json:"messaging_product"`
	Metadata         struct {
		DisplayPhoneNumber string `json:"display_phone_number"`
		PhoneNumberID      string `json:"phone_number_id"`
	} `json:"metadata"`
	Calls []callItem `json:"calls"`
}

type messageValue struct {
	Messages []struct {
		From      string `json:"from"`
		ID        string `json:"id"`
		Timestamp string `json:"timestamp"`
		Type      string `json:"type"`
		CallPermissionUpdate *struct {
			Response            string `json:"response"`
			ResponseSource      string `json:"response_source"`
			ExpirationTimestamp string `json:"expiration_timestamp"`
		} `json:"call_permission_update,omitempty"`
	} `json:"messages"`
}

// IngestCallingWebhook parses a verified webhook body and projects its
// contents into the SQLite store, tagging each row with tenant_id.
func IngestCallingWebhook(db *sql.DB, tenantID int64, raw []byte) error {
	var payload CallWebhookPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fmt.Errorf("decode webhook: %w", err)
	}
	for _, entry := range payload.Entry {
		for _, change := range entry.Changes {
			switch change.Field {
			case "calls":
				var v callValue
				if err := json.Unmarshal(change.Value, &v); err != nil {
					_ = storeRawEvent(db, tenantID, "", "raw", "", change.Value)
					continue
				}
				for _, c := range v.Calls {
					if err := upsertCall(db, tenantID, v.Metadata.PhoneNumberID, c); err != nil {
						fmt.Printf("calling: upsert call %s failed: %v\n", c.ID, err)
					}
					rawC, _ := json.Marshal(c)
					_ = storeRawEvent(db, tenantID, c.ID, c.Event, c.Status, rawC)
				}
			case "messages":
				var v messageValue
				if err := json.Unmarshal(change.Value, &v); err != nil {
					_ = storeRawEvent(db, tenantID, "", "raw", "", change.Value)
					continue
				}
				for _, m := range v.Messages {
					if m.CallPermissionUpdate != nil {
						if err := upsertCallPermission(db, tenantID, m.From, m.CallPermissionUpdate.Response, m.CallPermissionUpdate.ExpirationTimestamp, change.Value); err != nil {
							fmt.Printf("calling: upsert permission for %s failed: %v\n", m.From, err)
						}
						_ = storeRawEvent(db, tenantID, "", "permission_update", m.CallPermissionUpdate.Response, change.Value)
					}
				}
			default:
				_ = storeRawEvent(db, tenantID, "", "raw", change.Field, change.Value)
			}
		}
	}
	return nil
}

func upsertCall(db *sql.DB, tenantID int64, phoneNumberID string, c callItem) error {
	startedAt := parseEpoch(c.StartTime)
	terminatedAt := parseEpoch(c.EndTime)
	connectedAt := time.Time{}
	if c.Event == "connect" || strings.EqualFold(c.Status, "accepted") {
		connectedAt = parseEpoch(c.Timestamp)
	}

	// Record billing for the call when it terminates. Idempotent: usage is
	// keyed by call_id+service, so duplicate terminate events don't double-charge.
	if c.Event == "terminate" || strings.EqualFold(c.Status, "completed") || strings.EqualFold(c.Status, "terminated") {
		if c.Duration > 0 && tenantID > 0 {
			recordCallUsageOnce(db, tenantID, c.ID, c.Duration)
		}
	}
	var errCode, errTitle, errDetail string
	if len(c.Errors) > 0 {
		errCode = fmt.Sprintf("%d", c.Errors[0].Code)
		errTitle = c.Errors[0].Title
		errDetail = c.Errors[0].ErrorData.Details
		if errDetail == "" {
			errDetail = c.Errors[0].Message
		}
	}
	_, err := db.Exec(`
		INSERT INTO calls (
			call_id, tenant_id, direction, status, from_phone, to_phone, phone_number_id,
			started_at, connected_at, terminated_at, duration_seconds,
			sdp_type, sdp_body, error_code, error_title, error_detail,
			biz_opaque_callback_data, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(call_id) DO UPDATE SET
			tenant_id = COALESCE(NULLIF(excluded.tenant_id, 0), calls.tenant_id),
			status = excluded.status,
			direction = COALESCE(NULLIF(excluded.direction, ''), calls.direction),
			from_phone = COALESCE(NULLIF(excluded.from_phone, ''), calls.from_phone),
			to_phone = COALESCE(NULLIF(excluded.to_phone, ''), calls.to_phone),
			phone_number_id = COALESCE(NULLIF(excluded.phone_number_id, ''), calls.phone_number_id),
			started_at = COALESCE(calls.started_at, excluded.started_at),
			connected_at = COALESCE(calls.connected_at, excluded.connected_at),
			terminated_at = COALESCE(excluded.terminated_at, calls.terminated_at),
			duration_seconds = COALESCE(NULLIF(excluded.duration_seconds, 0), calls.duration_seconds),
			sdp_type = COALESCE(NULLIF(excluded.sdp_type, ''), calls.sdp_type),
			sdp_body = COALESCE(NULLIF(excluded.sdp_body, ''), calls.sdp_body),
			error_code = COALESCE(NULLIF(excluded.error_code, ''), calls.error_code),
			error_title = COALESCE(NULLIF(excluded.error_title, ''), calls.error_title),
			error_detail = COALESCE(NULLIF(excluded.error_detail, ''), calls.error_detail),
			biz_opaque_callback_data = COALESCE(NULLIF(excluded.biz_opaque_callback_data, ''), calls.biz_opaque_callback_data),
			updated_at = CURRENT_TIMESTAMP
	`, c.ID, tenantID, c.Direction, c.Status, c.From, c.To, phoneNumberID,
		nullIfZero(startedAt), nullIfZero(connectedAt), nullIfZero(terminatedAt), c.Duration,
		c.Session.SdpType, c.Session.SDP, errCode, errTitle, errDetail, c.BizOpaqueCallbackData,
	)
	return err
}

func upsertCallPermission(db *sql.DB, tenantID int64, waID, response, expiration string, rawPayload []byte) error {
	status := "no_permission"
	switch strings.ToLower(response) {
	case "accept":
		if expiration != "" {
			status = "temporary"
		} else {
			status = "permanent"
		}
	case "reject":
		status = "no_permission"
	}
	expTime := parseEpoch(expiration)
	_, err := db.Exec(`
		INSERT INTO call_permissions (tenant_id, wa_id, status, expiration_timestamp, last_updated, raw_payload)
		VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP, ?)
		ON CONFLICT(tenant_id, wa_id) DO UPDATE SET
			status = excluded.status,
			expiration_timestamp = excluded.expiration_timestamp,
			last_updated = CURRENT_TIMESTAMP,
			raw_payload = excluded.raw_payload
	`, tenantID, waID, status, nullIfZero(expTime), string(rawPayload))
	return err
}

func storeRawEvent(db *sql.DB, tenantID int64, callID, eventType, status string, payload []byte) error {
	_, err := db.Exec(
		`INSERT INTO call_events (tenant_id, call_id, event_type, status, payload_json) VALUES (?, ?, ?, ?, ?)`,
		tenantID, callID, eventType, status, string(payload),
	)
	return err
}

func parseEpoch(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	var n int64
	if _, err := fmt.Sscanf(s, "%d", &n); err == nil && n > 0 {
		if n > 1_000_000_000_000 {
			return time.UnixMilli(n)
		}
		return time.Unix(n, 0)
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

func nullIfZero(t time.Time) interface{} {
	if t.IsZero() {
		return nil
	}
	return t
}

// ---------- HTTP handlers ----------

// RegisterCallingRoutes wires Calling-related HTTP handlers onto the default
// ServeMux. Call once at startup, after EnsureCallingSchema.
func RegisterCallingRoutes(db *sql.DB) {
	// Per-tenant webhook
	http.HandleFunc("/webhook/", func(w http.ResponseWriter, r *http.Request) {
		slug := strings.TrimPrefix(r.URL.Path, "/webhook/")
		slug = strings.TrimSuffix(slug, "/")
		if slug == "" {
			http.Error(w, "Tenant slug required", http.StatusBadRequest)
			return
		}
		webhookHandler(w, r, db, slug)
	})

	// Legacy single-tenant webhook (uses env-seeded 'default' tenant if present)
	http.HandleFunc("/webhook", func(w http.ResponseWriter, r *http.Request) {
		webhookHandler(w, r, db, "default")
	})

	// Read endpoints for the Python MCP server
	http.HandleFunc("/api/calls", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		listCallsHandler(w, r, db)
	})
	http.HandleFunc("/api/calls/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		callID := strings.TrimPrefix(r.URL.Path, "/api/calls/")
		if strings.HasSuffix(callID, "/events") {
			getCallEventsHandler(w, r, db, strings.TrimSuffix(callID, "/events"))
			return
		}
		getCallHandler(w, r, db, callID)
	})
	http.HandleFunc("/api/call_permissions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		listCallPermissionsHandler(w, r, db)
	})

	// Tenant resolution endpoint used by the Python MCP server to fetch live
	// config (token + phone_number_id + graph version) for a given tenant.
	http.HandleFunc("/api/tenants/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		slug := strings.TrimPrefix(r.URL.Path, "/api/tenants/")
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
		_ = json.NewEncoder(w).Encode(t)
	})

	http.HandleFunc("/api/tenants", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ts, err := listTenants(db)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// Public read returns redacted secrets
		out := make([]Tenant, 0, len(ts))
		for _, t := range ts {
			out = append(out, t.Redacted())
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
}

func webhookHandler(w http.ResponseWriter, r *http.Request, db *sql.DB, slug string) {
	t, err := LookupTenantBySlug(db, slug)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if t == nil {
		http.Error(w, fmt.Sprintf("Unknown tenant: %s", slug), http.StatusNotFound)
		return
	}
	if !t.IsActive {
		http.Error(w, fmt.Sprintf("Tenant %s is inactive", slug), http.StatusServiceUnavailable)
		return
	}

	switch r.Method {
	case http.MethodGet:
		// Webhook verification handshake
		if t.WebhookVerifyToken == "" {
			http.Error(w, "Tenant has no webhook_verify_token configured", http.StatusServiceUnavailable)
			return
		}
		mode := r.URL.Query().Get("hub.mode")
		token := r.URL.Query().Get("hub.verify_token")
		challenge := r.URL.Query().Get("hub.challenge")
		if mode == "subscribe" && hmac.Equal([]byte(token), []byte(t.WebhookVerifyToken)) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(challenge))
			return
		}
		http.Error(w, "Verification failed", http.StatusForbidden)
		return
	case http.MethodPost:
		if t.AppSecret == "" {
			http.Error(w, "Tenant has no app_secret configured", http.StatusServiceUnavailable)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "Read body failed", http.StatusBadRequest)
			return
		}
		defer r.Body.Close()
		if !verifyHubSignature(t.AppSecret, body, r.Header.Get("X-Hub-Signature-256")) {
			http.Error(w, "Invalid signature", http.StatusUnauthorized)
			return
		}
		if err := IngestCallingWebhook(db, t.ID, body); err != nil {
			fmt.Printf("calling: ingest failed for tenant %s: %v\n", slug, err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"received":true}`))
		return
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// ---------- Read-only JSON projections for the MCP server ----------

type CallRow struct {
	CallID                string `json:"call_id"`
	TenantID              int64  `json:"tenant_id"`
	Direction             string `json:"direction"`
	Status                string `json:"status"`
	FromPhone             string `json:"from_phone"`
	ToPhone               string `json:"to_phone"`
	PhoneNumberID         string `json:"phone_number_id"`
	StartedAt             string `json:"started_at,omitempty"`
	ConnectedAt           string `json:"connected_at,omitempty"`
	TerminatedAt          string `json:"terminated_at,omitempty"`
	DurationSeconds       int64  `json:"duration_seconds"`
	SDPType               string `json:"sdp_type,omitempty"`
	ErrorCode             string `json:"error_code,omitempty"`
	ErrorTitle            string `json:"error_title,omitempty"`
	ErrorDetail           string `json:"error_detail,omitempty"`
	BizOpaqueCallbackData string `json:"biz_opaque_callback_data,omitempty"`
	UpdatedAt             string `json:"updated_at,omitempty"`
}

func scanCall(rows interface {
	Scan(dest ...interface{}) error
}) (CallRow, error) {
	var c CallRow
	var tenantID sql.NullInt64
	err := rows.Scan(&c.CallID, &tenantID, &c.Direction, &c.Status, &c.FromPhone, &c.ToPhone, &c.PhoneNumberID,
		&c.StartedAt, &c.ConnectedAt, &c.TerminatedAt, &c.DurationSeconds,
		&c.SDPType, &c.ErrorCode, &c.ErrorTitle, &c.ErrorDetail, &c.BizOpaqueCallbackData, &c.UpdatedAt)
	if tenantID.Valid {
		c.TenantID = tenantID.Int64
	}
	return c, err
}

const callSelectCols = `call_id, tenant_id, COALESCE(direction,''), COALESCE(status,''),
	COALESCE(from_phone,''), COALESCE(to_phone,''), COALESCE(phone_number_id,''),
	COALESCE(CAST(started_at AS TEXT),''), COALESCE(CAST(connected_at AS TEXT),''),
	COALESCE(CAST(terminated_at AS TEXT),''), COALESCE(duration_seconds,0),
	COALESCE(sdp_type,''), COALESCE(error_code,''), COALESCE(error_title,''),
	COALESCE(error_detail,''), COALESCE(biz_opaque_callback_data,''),
	COALESCE(CAST(updated_at AS TEXT),'')`

func listCallsHandler(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		_, _ = fmt.Sscanf(v, "%d", &limit)
	}
	if limit < 1 || limit > 500 {
		limit = 50
	}
	var args []interface{}
	q := `SELECT ` + callSelectCols + ` FROM calls`
	if slug := r.URL.Query().Get("tenant"); slug != "" {
		q += ` WHERE tenant_id = (SELECT id FROM tenants WHERE slug = ?)`
		args = append(args, slug)
	}
	q += ` ORDER BY updated_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := db.Query(q, args...)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	out := make([]CallRow, 0)
	for rows.Next() {
		c, err := scanCall(rows)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out = append(out, c)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func getCallHandler(w http.ResponseWriter, r *http.Request, db *sql.DB, callID string) {
	if callID == "" {
		http.Error(w, "Call ID required", http.StatusBadRequest)
		return
	}
	row := db.QueryRow(`SELECT `+callSelectCols+` FROM calls WHERE call_id = ?`, callID)
	c, err := scanCall(row)
	if err == sql.ErrNoRows {
		http.Error(w, "Call not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(c)
}

type CallEventRow struct {
	ID         int64  `json:"id"`
	TenantID   int64  `json:"tenant_id"`
	CallID     string `json:"call_id"`
	EventType  string `json:"event_type"`
	Status     string `json:"status"`
	Payload    string `json:"payload_json"`
	ReceivedAt string `json:"received_at"`
}

func getCallEventsHandler(w http.ResponseWriter, r *http.Request, db *sql.DB, callID string) {
	rows, err := db.Query(`
		SELECT id, COALESCE(tenant_id, 0), COALESCE(call_id,''), COALESCE(event_type,''),
			COALESCE(status,''), COALESCE(payload_json,''),
			COALESCE(CAST(received_at AS TEXT),'')
		FROM call_events WHERE call_id = ? ORDER BY received_at ASC`, callID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	out := make([]CallEventRow, 0)
	for rows.Next() {
		var e CallEventRow
		if err := rows.Scan(&e.ID, &e.TenantID, &e.CallID, &e.EventType, &e.Status, &e.Payload, &e.ReceivedAt); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out = append(out, e)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

type CallPermissionRow struct {
	TenantID            int64  `json:"tenant_id"`
	WaID                string `json:"wa_id"`
	Status              string `json:"status"`
	ExpirationTimestamp string `json:"expiration_timestamp,omitempty"`
	LastUpdated         string `json:"last_updated,omitempty"`
}

// recordCallUsageOnce books a whatsapp_call_minute usage record for a
// completed call, but only if we haven't booked one for this call_id yet.
// Prevents double-charge from duplicate webhook deliveries.
func recordCallUsageOnce(db *sql.DB, tenantID int64, callID string, durationSeconds int64) {
	if callID == "" || durationSeconds <= 0 {
		return
	}
	var existing int
	_ = db.QueryRow(`SELECT COUNT(*) FROM usage_ledger WHERE reference = ? AND service = 'whatsapp_call_minute'`, "call:"+callID).Scan(&existing)
	if existing > 0 {
		return
	}
	minutes := float64(durationSeconds) / 60.0
	if _, _, err := RecordUsage(db, tenantID, "whatsapp_call_minute", minutes, "minute", "call:"+callID); err != nil {
		fmt.Printf("billing: failed to record call usage for %s: %v\n", callID, err)
	}
}

func listCallPermissionsHandler(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	var args []interface{}
	q := `SELECT COALESCE(tenant_id,0), wa_id, COALESCE(status,''), COALESCE(CAST(expiration_timestamp AS TEXT),''), COALESCE(CAST(last_updated AS TEXT),'') FROM call_permissions`
	if slug := r.URL.Query().Get("tenant"); slug != "" {
		q += ` WHERE tenant_id = (SELECT id FROM tenants WHERE slug = ?)`
		args = append(args, slug)
	}
	q += ` ORDER BY last_updated DESC LIMIT 200`
	rows, err := db.Query(q, args...)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	out := make([]CallPermissionRow, 0)
	for rows.Next() {
		var p CallPermissionRow
		if err := rows.Scan(&p.TenantID, &p.WaID, &p.Status, &p.ExpirationTimestamp, &p.LastUpdated); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out = append(out, p)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
