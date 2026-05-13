package main

// Prepaid wallet + metered usage billing.
//
// Design goals (super simple for end users):
//   1. ONE balance per tenant, in cents, in their chosen currency.
//   2. Top up in fixed bundles ($10 / $25 / $100). Today these are recorded
//      as manual credits — Stripe integration drops in later behind the
//      same interface.
//   3. Every metered event (a sent message, a completed call minute, an
//      AI-agent minute) writes a usage_ledger row with the cost the wallet
//      was debited. Total transparency.
//   4. Rate cards are JSON-encoded so users can adjust pricing (e.g. when
//      Meta updates their public rate, or to add their own platform fee)
//      without a code change.
//
// Cost units across services:
//   - whatsapp_text_message     per message  (Meta + platform fee)
//   - whatsapp_call_minute      per minute   (Meta Calling API)
//   - openai_realtime_minute    per minute   (OpenAI Realtime API)
//   - platform_fee_percent      multiplier   applied on top of raw cost

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// Default rate card used when a tenant has no override. Values in USD per unit.
// Edit via /admin/api/rate-card without changing code.
const defaultRateCardJSON = `{
  "currency": "USD",
  "items": {
    "whatsapp_text_message":      {"unit": "message", "unit_cost_cents": 0.5,  "description": "Meta Cloud API outbound message (estimate)"},
    "whatsapp_call_minute":       {"unit": "minute",  "unit_cost_cents": 3.0,  "description": "Meta Calling API per-minute (region average)"},
    "openai_realtime_minute":     {"unit": "minute",  "unit_cost_cents": 12.0, "description": "OpenAI Realtime API estimated per-minute"},
    "platform_fee_percent":       10
  },
  "bundles": [
    {"label": "$10",  "amount_cents": 1000,  "highlight": false},
    {"label": "$25",  "amount_cents": 2500,  "highlight": true},
    {"label": "$100", "amount_cents": 10000, "highlight": false}
  ]
}`

// EnsureBillingSchema creates the wallet, usage_ledger, and rate_cards tables.
// Idempotent — safe to call every boot.
func EnsureBillingSchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS wallets (
			tenant_id INTEGER PRIMARY KEY,
			currency TEXT NOT NULL DEFAULT 'USD',
			balance_cents INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (tenant_id) REFERENCES tenants(id)
		);

		CREATE TABLE IF NOT EXISTS usage_ledger (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			tenant_id INTEGER NOT NULL,
			service TEXT NOT NULL,
			units REAL NOT NULL,
			unit_label TEXT,
			cost_cents INTEGER NOT NULL,
			currency TEXT NOT NULL DEFAULT 'USD',
			reference TEXT,
			recorded_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (tenant_id) REFERENCES tenants(id)
		);
		CREATE INDEX IF NOT EXISTS idx_usage_ledger_tenant ON usage_ledger(tenant_id, recorded_at);
		CREATE INDEX IF NOT EXISTS idx_usage_ledger_service ON usage_ledger(service, recorded_at);

		CREATE TABLE IF NOT EXISTS wallet_transactions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			tenant_id INTEGER NOT NULL,
			kind TEXT NOT NULL,
			amount_cents INTEGER NOT NULL,
			balance_after_cents INTEGER NOT NULL,
			memo TEXT,
			reference TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (tenant_id) REFERENCES tenants(id)
		);
		CREATE INDEX IF NOT EXISTS idx_wallet_tx_tenant ON wallet_transactions(tenant_id, created_at);

		CREATE TABLE IF NOT EXISTS rate_cards (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			tenant_id INTEGER,
			payload_json TEXT NOT NULL,
			is_default INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		);
		CREATE UNIQUE INDEX IF NOT EXISTS uniq_rate_card_default ON rate_cards(is_default) WHERE is_default = 1;
	`)
	if err != nil {
		return err
	}

	// Seed the default rate card if none exists.
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM rate_cards WHERE is_default = 1`).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		if _, err := db.Exec(`INSERT INTO rate_cards (tenant_id, payload_json, is_default) VALUES (NULL, ?, 1)`, defaultRateCardJSON); err != nil {
			return err
		}
	}
	return nil
}

// RateCard models the JSON rate card config. Loaded via getActiveRateCard().
type RateCard struct {
	Currency string                       `json:"currency"`
	Items    map[string]json.RawMessage   `json:"items"`
	Bundles  []map[string]interface{}     `json:"bundles"`
}

// RateCardItem is each priced item inside a rate card.
type RateCardItem struct {
	Unit          string  `json:"unit"`
	UnitCostCents float64 `json:"unit_cost_cents"`
	Description   string  `json:"description"`
}

// getActiveRateCard returns the rate card for a tenant (per-tenant override
// if present, otherwise the default). Returns the raw JSON string AND a
// parsed RateCard for code paths that need typed access.
func getActiveRateCard(db *sql.DB, tenantID int64) (string, *RateCard, error) {
	var raw string
	if tenantID > 0 {
		err := db.QueryRow(`SELECT payload_json FROM rate_cards WHERE tenant_id = ? ORDER BY id DESC LIMIT 1`, tenantID).Scan(&raw)
		if err == nil && raw != "" {
			rc := &RateCard{}
			if jerr := json.Unmarshal([]byte(raw), rc); jerr == nil {
				return raw, rc, nil
			}
		}
	}
	err := db.QueryRow(`SELECT payload_json FROM rate_cards WHERE is_default = 1 LIMIT 1`).Scan(&raw)
	if err != nil {
		return "", nil, err
	}
	rc := &RateCard{}
	if err := json.Unmarshal([]byte(raw), rc); err != nil {
		return raw, nil, err
	}
	return raw, rc, nil
}

// platformFeePercent extracts the platform fee from a rate card; 0 if missing.
func platformFeePercent(rc *RateCard) float64 {
	if rc == nil {
		return 0
	}
	raw, ok := rc.Items["platform_fee_percent"]
	if !ok {
		return 0
	}
	var v float64
	if err := json.Unmarshal(raw, &v); err == nil {
		return v
	}
	return 0
}

// itemRate returns the unit_cost_cents for a service key (e.g. "whatsapp_call_minute").
func itemRate(rc *RateCard, key string) float64 {
	if rc == nil {
		return 0
	}
	raw, ok := rc.Items[key]
	if !ok {
		return 0
	}
	var item RateCardItem
	if err := json.Unmarshal(raw, &item); err == nil {
		return item.UnitCostCents
	}
	return 0
}

// computeCostCents converts a metered unit count for a service into cost in
// cents, applying the rate card item + platform fee. Returns integer cents
// (rounded up to avoid undercharging on fractions of a cent).
func computeCostCents(rc *RateCard, service string, units float64) int64 {
	base := itemRate(rc, service) * units
	fee := platformFeePercent(rc)
	if fee > 0 {
		base = base * (1.0 + fee/100.0)
	}
	if base <= 0 {
		return 0
	}
	// Round up to the nearest cent so we never under-charge.
	rounded := int64(base)
	if base > float64(rounded) {
		rounded++
	}
	return rounded
}

// RecordUsage logs a metered event and debits the tenant's wallet.
// Returns the cost in cents and the new balance. If service has no rate
// in the rate card, cost is 0 and the wallet is untouched.
func RecordUsage(db *sql.DB, tenantID int64, service string, units float64, unitLabel, reference string) (int64, int64, error) {
	if tenantID <= 0 {
		return 0, 0, errors.New("tenant_id is required to record usage")
	}
	_, rc, err := getActiveRateCard(db, tenantID)
	if err != nil {
		return 0, 0, fmt.Errorf("load rate card: %w", err)
	}
	cost := computeCostCents(rc, service, units)
	currency := "USD"
	if rc != nil && rc.Currency != "" {
		currency = rc.Currency
	}

	tx, err := db.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()

	// Ensure wallet row exists.
	if _, err := tx.Exec(`INSERT OR IGNORE INTO wallets (tenant_id, currency) VALUES (?, ?)`, tenantID, currency); err != nil {
		return 0, 0, err
	}

	// Insert usage record.
	if _, err := tx.Exec(`
		INSERT INTO usage_ledger (tenant_id, service, units, unit_label, cost_cents, currency, reference)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, tenantID, service, units, unitLabel, cost, currency, reference); err != nil {
		return 0, 0, err
	}

	// Debit wallet (allow negative — overdraft is visible in UI).
	var newBalance int64
	if cost > 0 {
		if _, err := tx.Exec(`UPDATE wallets SET balance_cents = balance_cents - ?, updated_at = CURRENT_TIMESTAMP WHERE tenant_id = ?`, cost, tenantID); err != nil {
			return 0, 0, err
		}
		if err := tx.QueryRow(`SELECT balance_cents FROM wallets WHERE tenant_id = ?`, tenantID).Scan(&newBalance); err != nil {
			return 0, 0, err
		}
		memo := fmt.Sprintf("Usage: %s x %.2f", service, units)
		if _, err := tx.Exec(`
			INSERT INTO wallet_transactions (tenant_id, kind, amount_cents, balance_after_cents, memo, reference)
			VALUES (?, 'debit', ?, ?, ?, ?)
		`, tenantID, -cost, newBalance, memo, reference); err != nil {
			return 0, 0, err
		}
	} else {
		if err := tx.QueryRow(`SELECT balance_cents FROM wallets WHERE tenant_id = ?`, tenantID).Scan(&newBalance); err != nil {
			return 0, 0, err
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return cost, newBalance, nil
}

// TopUpWallet credits the wallet by amountCents and records a transaction.
// Today this is a manual credit (no real payments). When Stripe / Razorpay
// is added, the payment-confirmation handler calls this same function.
func TopUpWallet(db *sql.DB, tenantID int64, amountCents int64, memo, reference string) (int64, error) {
	if amountCents <= 0 {
		return 0, errors.New("amount must be positive")
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`INSERT OR IGNORE INTO wallets (tenant_id, currency) VALUES (?, 'USD')`, tenantID); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE wallets SET balance_cents = balance_cents + ?, updated_at = CURRENT_TIMESTAMP WHERE tenant_id = ?`, amountCents, tenantID); err != nil {
		return 0, err
	}
	var newBalance int64
	if err := tx.QueryRow(`SELECT balance_cents FROM wallets WHERE tenant_id = ?`, tenantID).Scan(&newBalance); err != nil {
		return 0, err
	}
	if memo == "" {
		memo = "Top-up"
	}
	if _, err := tx.Exec(`
		INSERT INTO wallet_transactions (tenant_id, kind, amount_cents, balance_after_cents, memo, reference)
		VALUES (?, 'credit', ?, ?, ?, ?)
	`, tenantID, amountCents, newBalance, memo, reference); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return newBalance, nil
}

// GetWallet returns the wallet row plus a 30-day usage summary.
type WalletSnapshot struct {
	TenantID        int64                    `json:"tenant_id"`
	TenantSlug      string                   `json:"tenant_slug"`
	Currency        string                   `json:"currency"`
	BalanceCents    int64                    `json:"balance_cents"`
	BalanceDisplay  string                   `json:"balance_display"`
	Updated         string                   `json:"updated_at,omitempty"`
	Usage30Days     []ServiceUsage           `json:"usage_30d"`
	UsageToday      []ServiceUsage           `json:"usage_today"`
	Coverage        map[string]float64       `json:"coverage_estimate"`
}

type ServiceUsage struct {
	Service   string  `json:"service"`
	Units     float64 `json:"units"`
	UnitLabel string  `json:"unit_label"`
	CostCents int64   `json:"cost_cents"`
}

func formatMoney(cents int64, currency string) string {
	sign := ""
	if cents < 0 {
		sign = "-"
		cents = -cents
	}
	dollars := cents / 100
	pennies := cents % 100
	if currency == "" {
		currency = "USD"
	}
	symbol := currency
	if currency == "USD" {
		symbol = "$"
	}
	return fmt.Sprintf("%s%s%d.%02d", sign, symbol, dollars, pennies)
}

// GetWalletSnapshot fetches the wallet + usage rollups for one tenant.
func GetWalletSnapshot(db *sql.DB, tenantID int64) (*WalletSnapshot, error) {
	snap := &WalletSnapshot{TenantID: tenantID, Currency: "USD"}
	_ = db.QueryRow(`INSERT OR IGNORE INTO wallets (tenant_id, currency) VALUES (?, 'USD')`, tenantID)
	_ = db.QueryRow(`SELECT slug FROM tenants WHERE id = ?`, tenantID).Scan(&snap.TenantSlug)

	var balance int64
	var currency string
	var updated string
	row := db.QueryRow(`SELECT COALESCE(balance_cents,0), COALESCE(currency,'USD'), COALESCE(CAST(updated_at AS TEXT),'') FROM wallets WHERE tenant_id = ?`, tenantID)
	if err := row.Scan(&balance, &currency, &updated); err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	snap.BalanceCents = balance
	snap.Currency = currency
	snap.BalanceDisplay = formatMoney(balance, currency)
	snap.Updated = updated

	// 30-day rollup
	usageRows, err := db.Query(`
		SELECT service, COALESCE(SUM(units),0), COALESCE(unit_label,''), COALESCE(SUM(cost_cents),0)
		FROM usage_ledger
		WHERE tenant_id = ? AND recorded_at >= datetime('now','-30 days')
		GROUP BY service
		ORDER BY SUM(cost_cents) DESC
	`, tenantID)
	if err == nil {
		defer usageRows.Close()
		for usageRows.Next() {
			var u ServiceUsage
			if err := usageRows.Scan(&u.Service, &u.Units, &u.UnitLabel, &u.CostCents); err == nil {
				snap.Usage30Days = append(snap.Usage30Days, u)
			}
		}
	}

	// Today
	todayRows, err := db.Query(`
		SELECT service, COALESCE(SUM(units),0), COALESCE(unit_label,''), COALESCE(SUM(cost_cents),0)
		FROM usage_ledger
		WHERE tenant_id = ? AND date(recorded_at) = date('now')
		GROUP BY service
		ORDER BY SUM(cost_cents) DESC
	`, tenantID)
	if err == nil {
		defer todayRows.Close()
		for todayRows.Next() {
			var u ServiceUsage
			if err := todayRows.Scan(&u.Service, &u.Units, &u.UnitLabel, &u.CostCents); err == nil {
				snap.UsageToday = append(snap.UsageToday, u)
			}
		}
	}

	// Coverage estimate: "$10 ≈ N units of service X" for each service.
	_, rc, _ := getActiveRateCard(db, tenantID)
	snap.Coverage = computeCoverage(rc, balance)
	return snap, nil
}

func computeCoverage(rc *RateCard, balance int64) map[string]float64 {
	out := map[string]float64{}
	if rc == nil || balance <= 0 {
		return out
	}
	for key := range rc.Items {
		if key == "platform_fee_percent" {
			continue
		}
		rate := itemRate(rc, key)
		if rate <= 0 {
			continue
		}
		effective := rate * (1.0 + platformFeePercent(rc)/100.0)
		out[key] = float64(balance) / effective
	}
	return out
}

// ---------- HTTP handlers ----------

func handleWalletGet(w http.ResponseWriter, r *http.Request, db *sql.DB, slug string) {
	t, err := LookupTenantBySlug(db, slug)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if t == nil {
		http.Error(w, "Tenant not found", http.StatusNotFound)
		return
	}
	snap, err := GetWalletSnapshot(db, t.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func handleWalletTopUp(w http.ResponseWriter, r *http.Request, db *sql.DB, slug string) {
	t, err := LookupTenantBySlug(db, slug)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if t == nil {
		http.Error(w, "Tenant not found", http.StatusNotFound)
		return
	}
	var body struct {
		AmountCents int64  `json:"amount_cents"`
		Memo        string `json:"memo"`
		Reference   string `json:"reference"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	if body.AmountCents <= 0 {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "message": "amount_cents must be positive"})
		return
	}
	balance, err := TopUpWallet(db, t.ID, body.AmountCents, body.Memo, body.Reference)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": false, "message": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"ok":             true,
		"balance_cents":  balance,
		"balance_display": formatMoney(balance, "USD"),
	})
}

// handleRateCardGet returns the active rate card for a tenant (or the global default).
func handleRateCardGet(w http.ResponseWriter, r *http.Request, db *sql.DB, slug string) {
	tenantID := int64(0)
	if slug != "" {
		t, _ := LookupTenantBySlug(db, slug)
		if t != nil {
			tenantID = t.ID
		}
	}
	raw, rc, err := getActiveRateCard(db, tenantID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"raw":        raw,
		"parsed":     rc,
		"tenant_id":  tenantID,
	})
}

// handleRateCardPut writes a tenant-scoped rate card (or the global default if no slug).
func handleRateCardPut(w http.ResponseWriter, r *http.Request, db *sql.DB, slug string) {
	body, err := readJSONBody(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	payload, ok := body["payload"].(string)
	if !ok || payload == "" {
		http.Error(w, "payload (JSON string) is required", http.StatusBadRequest)
		return
	}
	// Validate JSON.
	rc := &RateCard{}
	if err := json.Unmarshal([]byte(payload), rc); err != nil {
		http.Error(w, "invalid rate card JSON: "+err.Error(), http.StatusBadRequest)
		return
	}

	if slug == "" {
		// Update global default.
		if _, err := db.Exec(`UPDATE rate_cards SET payload_json = ?, updated_at = CURRENT_TIMESTAMP WHERE is_default = 1`, payload); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "scope": "default"})
		return
	}

	t, err := LookupTenantBySlug(db, slug)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if t == nil {
		http.Error(w, "Tenant not found", http.StatusNotFound)
		return
	}
	// Upsert per-tenant rate card.
	var existingID int64
	_ = db.QueryRow(`SELECT id FROM rate_cards WHERE tenant_id = ? LIMIT 1`, t.ID).Scan(&existingID)
	if existingID > 0 {
		_, err = db.Exec(`UPDATE rate_cards SET payload_json = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, payload, existingID)
	} else {
		_, err = db.Exec(`INSERT INTO rate_cards (tenant_id, payload_json, is_default) VALUES (?, ?, 0)`, t.ID, payload)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"ok": true, "scope": "tenant:" + slug})
}

// handleWalletTransactions returns paginated wallet history for a tenant.
func handleWalletTransactions(w http.ResponseWriter, r *http.Request, db *sql.DB, slug string) {
	t, err := LookupTenantBySlug(db, slug)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if t == nil {
		http.Error(w, "Tenant not found", http.StatusNotFound)
		return
	}
	rows, err := db.Query(`
		SELECT id, kind, amount_cents, balance_after_cents, COALESCE(memo,''),
			COALESCE(reference,''), COALESCE(CAST(created_at AS TEXT),'')
		FROM wallet_transactions
		WHERE tenant_id = ?
		ORDER BY created_at DESC
		LIMIT 200
	`, t.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type tx struct {
		ID                int64  `json:"id"`
		Kind              string `json:"kind"`
		AmountCents       int64  `json:"amount_cents"`
		BalanceAfterCents int64  `json:"balance_after_cents"`
		Memo              string `json:"memo"`
		Reference         string `json:"reference"`
		CreatedAt         string `json:"created_at"`
	}
	var out []tx
	for rows.Next() {
		var t1 tx
		if err := rows.Scan(&t1.ID, &t1.Kind, &t1.AmountCents, &t1.BalanceAfterCents, &t1.Memo, &t1.Reference, &t1.CreatedAt); err == nil {
			out = append(out, t1)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func readJSONBody(r *http.Request) (map[string]interface{}, error) {
	var b map[string]interface{}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&b); err != nil {
		return nil, err
	}
	return b, nil
}

// ---------- Ops dashboard ----------

type OpsSnapshot struct {
	WhatsAppLoggedIn   bool             `json:"whatsapp_logged_in"`
	ActiveCalls        int              `json:"active_calls"`
	CallsToday         int              `json:"calls_today"`
	MinutesToday       float64          `json:"minutes_today"`
	MessagesToday      int              `json:"messages_today"`
	CostTodayCents     int64            `json:"cost_today_cents"`
	CostTodayDisplay   string           `json:"cost_today_display"`
	TotalBalanceCents  int64            `json:"total_balance_cents"`
	TotalBalanceDisp   string           `json:"total_balance_display"`
	RecentEvents       []OpsEvent       `json:"recent_events"`
	GeneratedAt        string           `json:"generated_at"`
}

type OpsEvent struct {
	ID         int64  `json:"id"`
	TenantSlug string `json:"tenant_slug"`
	CallID     string `json:"call_id"`
	EventType  string `json:"event_type"`
	Status     string `json:"status"`
	ReceivedAt string `json:"received_at"`
}

func computeOps(db *sql.DB) OpsSnapshot {
	_, loggedIn, _ := globalQR.Snapshot()
	snap := OpsSnapshot{
		WhatsAppLoggedIn: loggedIn,
		GeneratedAt:      time.Now().UTC().Format(time.RFC3339),
	}
	// Active = calls with status indicating in-progress (or no terminated_at)
	_ = db.QueryRow(`SELECT COUNT(*) FROM calls WHERE terminated_at IS NULL AND (status IS NULL OR LOWER(status) NOT IN ('completed','rejected','failed','terminated'))`).Scan(&snap.ActiveCalls)
	_ = db.QueryRow(`SELECT COUNT(*) FROM calls WHERE date(updated_at) = date('now')`).Scan(&snap.CallsToday)
	var minSecs sql.NullFloat64
	_ = db.QueryRow(`SELECT COALESCE(SUM(duration_seconds),0) FROM calls WHERE date(updated_at) = date('now')`).Scan(&minSecs)
	snap.MinutesToday = minSecs.Float64 / 60.0
	_ = db.QueryRow(`SELECT COALESCE(SUM(CASE WHEN service='whatsapp_text_message' THEN units ELSE 0 END), 0) FROM usage_ledger WHERE date(recorded_at) = date('now')`).Scan(&snap.MessagesToday)
	_ = db.QueryRow(`SELECT COALESCE(SUM(cost_cents),0) FROM usage_ledger WHERE date(recorded_at) = date('now')`).Scan(&snap.CostTodayCents)
	snap.CostTodayDisplay = formatMoney(snap.CostTodayCents, "USD")
	_ = db.QueryRow(`SELECT COALESCE(SUM(balance_cents),0) FROM wallets`).Scan(&snap.TotalBalanceCents)
	snap.TotalBalanceDisp = formatMoney(snap.TotalBalanceCents, "USD")

	rows, err := db.Query(`
		SELECT ce.id, COALESCE(t.slug,''), COALESCE(ce.call_id,''), COALESCE(ce.event_type,''),
			COALESCE(ce.status,''), COALESCE(CAST(ce.received_at AS TEXT),'')
		FROM call_events ce
		LEFT JOIN tenants t ON t.id = ce.tenant_id
		ORDER BY ce.received_at DESC
		LIMIT 20
	`)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var e OpsEvent
			if err := rows.Scan(&e.ID, &e.TenantSlug, &e.CallID, &e.EventType, &e.Status, &e.ReceivedAt); err == nil {
				snap.RecentEvents = append(snap.RecentEvents, e)
			}
		}
	}
	return snap
}

