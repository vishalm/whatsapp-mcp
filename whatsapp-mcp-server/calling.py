"""High-level Calling operations exposed to the MCP layer.

This module wraps `cloud_api` with three additional concerns:

  1. Tenant resolution: each public function accepts `tenant: Optional[str]`.
     None falls back to WHATSAPP_DEFAULT_TENANT env (default "default").
  2. Call/event history reads: the bridge already persists webhook events to
     SQLite under store/messages.db. We expose list/get helpers so the LLM
     can reason about past calls without re-polling Graph API.
  3. Smart auto-permission: `initiate_call_smart` checks permission state
     before placing the call and falls back to sending a permission request
     if the customer hasn't granted call rights.

All functions return JSON-serializable dicts so the MCP server can hand them
to the LLM directly.
"""

from __future__ import annotations

import os
import sqlite3
from typing import Any, Optional

import requests

import cloud_api

MESSAGES_DB_PATH = os.path.join(
    os.path.dirname(os.path.abspath(__file__)), "..", "whatsapp-bridge", "store", "messages.db"
)
BRIDGE_URL = os.environ.get("WHATSAPP_BRIDGE_URL", "http://localhost:8080")


def _connect_db() -> sqlite3.Connection:
    conn = sqlite3.connect(MESSAGES_DB_PATH)
    conn.row_factory = sqlite3.Row
    return conn


def _resolve_tenant(slug: Optional[str]) -> cloud_api.TenantConfig:
    return cloud_api.get_tenant(slug)


# ---------- Tenant management surface (read-only from the MCP) ----------

def list_tenants() -> list[dict[str, Any]]:
    """Return all configured tenants (secrets redacted by the bridge)."""
    return cloud_api.list_tenants()


def ping_tenant(tenant: Optional[str] = None) -> dict[str, Any]:
    """Hit Graph API to validate the tenant's credentials and phone number ID."""
    cfg = _resolve_tenant(tenant)
    return {
        "tenant": cfg.slug,
        "phone_number_id": cfg.phone_number_id,
        "result": cloud_api.ping(cfg),
    }


# ---------- Call lifecycle ----------

def initiate_call(
    to: str,
    sdp: Optional[str] = None,
    sdp_type: str = "offer",
    biz_opaque_callback_data: Optional[str] = None,
    tenant: Optional[str] = None,
) -> dict[str, Any]:
    cfg = _resolve_tenant(tenant)
    return cloud_api.initiate_call(cfg, to, sdp=sdp, sdp_type=sdp_type,
                                   biz_opaque_callback_data=biz_opaque_callback_data)


def initiate_call_smart(
    to: str,
    sdp: Optional[str] = None,
    sdp_type: str = "offer",
    biz_opaque_callback_data: Optional[str] = None,
    tenant: Optional[str] = None,
    request_permission_if_missing: bool = True,
) -> dict[str, Any]:
    """Call-with-guardrails: check permission first; if missing and
    request_permission_if_missing is True, send a permission request and
    return without placing the call. Otherwise place the call."""
    cfg = _resolve_tenant(tenant)
    permission = cloud_api.get_call_permission_state(cfg, user_wa_id=to)
    status = (permission.get("permission", {}) if isinstance(permission, dict) else {}).get("status") \
        or permission.get("status")
    if status and status != "no_permission":
        result = cloud_api.initiate_call(cfg, to, sdp=sdp, sdp_type=sdp_type,
                                         biz_opaque_callback_data=biz_opaque_callback_data)
        return {"placed": True, "permission_status": status, "result": result}
    if request_permission_if_missing:
        perm_result = cloud_api.send_call_permission_request(cfg, to)
        return {
            "placed": False,
            "permission_status": status or "no_permission",
            "permission_request_sent": True,
            "result": perm_result,
            "message": "No permission to call this user — sent a permission request. "
                       "Retry initiate_call once the user accepts (you'll see the "
                       "permission_update webhook arrive).",
        }
    result = cloud_api.initiate_call(cfg, to, sdp=sdp, sdp_type=sdp_type,
                                     biz_opaque_callback_data=biz_opaque_callback_data)
    return {"placed": True, "permission_status": status or "no_permission", "result": result}


def pre_accept_call(call_id: str, sdp: str, sdp_type: str = "answer",
                    tenant: Optional[str] = None) -> dict[str, Any]:
    cfg = _resolve_tenant(tenant)
    return cloud_api.pre_accept_call(cfg, call_id, sdp, sdp_type=sdp_type)


def accept_call(call_id: str, sdp: str, sdp_type: str = "answer",
                tenant: Optional[str] = None) -> dict[str, Any]:
    cfg = _resolve_tenant(tenant)
    return cloud_api.accept_call(cfg, call_id, sdp, sdp_type=sdp_type)


def reject_call(call_id: str, tenant: Optional[str] = None) -> dict[str, Any]:
    cfg = _resolve_tenant(tenant)
    return cloud_api.reject_call(cfg, call_id)


def terminate_call(call_id: str, tenant: Optional[str] = None) -> dict[str, Any]:
    cfg = _resolve_tenant(tenant)
    return cloud_api.terminate_call(cfg, call_id)


# ---------- Permissions ----------

def request_call_permission(to: str, tenant: Optional[str] = None) -> dict[str, Any]:
    cfg = _resolve_tenant(tenant)
    return cloud_api.send_call_permission_request(cfg, to)


def get_call_permission(user_wa_id: str, tenant: Optional[str] = None) -> dict[str, Any]:
    cfg = _resolve_tenant(tenant)
    live = cloud_api.get_call_permission_state(cfg, user_wa_id=user_wa_id)
    # Best-effort enrichment with locally cached state
    cached = _get_cached_permission(cfg.slug, user_wa_id)
    return {"live": live, "cached": cached}


def _get_cached_permission(tenant_slug: str, wa_id: str) -> Optional[dict[str, Any]]:
    try:
        with _connect_db() as conn:
            row = conn.execute(
                """
                SELECT cp.tenant_id, cp.wa_id, cp.status, cp.expiration_timestamp,
                       cp.last_updated, t.slug
                FROM call_permissions cp
                JOIN tenants t ON t.id = cp.tenant_id
                WHERE t.slug = ? AND cp.wa_id = ?
                """,
                (tenant_slug, wa_id),
            ).fetchone()
            return dict(row) if row else None
    except sqlite3.Error:
        return None


# ---------- Settings ----------

def get_calling_settings(tenant: Optional[str] = None) -> dict[str, Any]:
    cfg = _resolve_tenant(tenant)
    return cloud_api.get_calling_settings(cfg)


def update_calling_settings(settings: dict[str, Any], tenant: Optional[str] = None) -> dict[str, Any]:
    cfg = _resolve_tenant(tenant)
    return cloud_api.update_calling_settings(cfg, settings)


# ---------- Call history (reads from bridge SQLite) ----------

def list_calls(tenant: Optional[str] = None, limit: int = 50) -> list[dict[str, Any]]:
    """List recent calls. When tenant is given, filter to that tenant only."""
    params: dict[str, Any] = {"limit": max(1, min(int(limit), 500))}
    if tenant:
        params["tenant"] = tenant
    try:
        resp = requests.get(f"{BRIDGE_URL}/api/calls", params=params, timeout=10)
        resp.raise_for_status()
        return resp.json() or []
    except requests.RequestException as e:
        raise cloud_api.CloudAPIError(f"Could not reach bridge to list calls: {e}") from e


def get_call(call_id: str) -> Optional[dict[str, Any]]:
    try:
        resp = requests.get(f"{BRIDGE_URL}/api/calls/{call_id}", timeout=10)
        if resp.status_code == 404:
            return None
        resp.raise_for_status()
        return resp.json()
    except requests.RequestException as e:
        raise cloud_api.CloudAPIError(f"Could not reach bridge to get call: {e}") from e


def get_call_events(call_id: str) -> list[dict[str, Any]]:
    try:
        resp = requests.get(f"{BRIDGE_URL}/api/calls/{call_id}/events", timeout=10)
        resp.raise_for_status()
        return resp.json() or []
    except requests.RequestException as e:
        raise cloud_api.CloudAPIError(f"Could not reach bridge for call events: {e}") from e


# ---------- Wallet / billing ----------

ADMIN_USER = os.environ.get("ADMIN_USER", "admin")
ADMIN_PASS = os.environ.get("ADMIN_PASS", "changeme")


def _admin_auth() -> tuple[str, str]:
    return (ADMIN_USER, ADMIN_PASS)


def record_usage(tenant_slug: str, service: str, units: float,
                 unit_label: str = "", reference: str = "") -> dict[str, Any]:
    """Tell the bridge to record a metered usage event and debit the tenant wallet.

    Called from the messaging path (1 message = 1 unit of whatsapp_text_message)
    and from the Realtime AI adapter (every N seconds of AI talk time).
    Failures are non-fatal — they're logged but don't block the user's action.
    """
    try:
        resp = requests.post(
            f"{BRIDGE_URL}/admin/api/usage",
            auth=_admin_auth(),
            json={
                "tenant_slug": tenant_slug,
                "service": service,
                "units": units,
                "unit_label": unit_label,
                "reference": reference,
            },
            timeout=5,
        )
        if resp.status_code == 200:
            return resp.json()
        return {"ok": False, "error": f"HTTP {resp.status_code}", "body": resp.text}
    except requests.RequestException as e:
        return {"ok": False, "error": str(e)}


def get_wallet(tenant: Optional[str] = None) -> dict[str, Any]:
    """Fetch wallet snapshot (balance + usage rollups) for a tenant."""
    slug = (tenant or os.environ.get("WHATSAPP_DEFAULT_TENANT", "default")).strip().lower()
    resp = requests.get(f"{BRIDGE_URL}/admin/api/tenants/{slug}/wallet", auth=_admin_auth(), timeout=10)
    if resp.status_code == 200:
        return resp.json()
    raise cloud_api.CloudAPIError(f"Wallet fetch failed [{resp.status_code}]: {resp.text}", resp.status_code)


def top_up_wallet(amount_cents: int, memo: str = "MCP-initiated top-up",
                  tenant: Optional[str] = None) -> dict[str, Any]:
    """Add credit to a tenant's wallet (admin-auth only). Returns new balance."""
    slug = (tenant or os.environ.get("WHATSAPP_DEFAULT_TENANT", "default")).strip().lower()
    resp = requests.post(
        f"{BRIDGE_URL}/admin/api/tenants/{slug}/wallet/top-up",
        auth=_admin_auth(),
        json={"amount_cents": int(amount_cents), "memo": memo},
        timeout=10,
    )
    if resp.status_code == 200:
        return resp.json()
    raise cloud_api.CloudAPIError(f"Top-up failed [{resp.status_code}]: {resp.text}", resp.status_code)


def list_wallet_transactions(tenant: Optional[str] = None) -> list[dict[str, Any]]:
    slug = (tenant or os.environ.get("WHATSAPP_DEFAULT_TENANT", "default")).strip().lower()
    resp = requests.get(f"{BRIDGE_URL}/admin/api/tenants/{slug}/wallet/transactions",
                        auth=_admin_auth(), timeout=10)
    if resp.status_code == 200:
        return resp.json() or []
    raise cloud_api.CloudAPIError(f"Transactions fetch failed [{resp.status_code}]: {resp.text}", resp.status_code)


# ---------- Admin URL ----------

def admin_url() -> str:
    """The URL where humans can manage tenants via the config page."""
    return f"{BRIDGE_URL}/admin"
