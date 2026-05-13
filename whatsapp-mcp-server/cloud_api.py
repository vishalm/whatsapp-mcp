"""Multi-tenant WhatsApp Cloud API client for the Calling endpoints.

Tenants are stored in the Go bridge's SQLite database. This module fetches a
tenant's config via the bridge (GET /api/tenants/{slug}) and signs Graph API
requests with that tenant's access token. The Python MCP server never holds
credentials in memory long-term — it pulls fresh config per call so admin
edits take effect immediately.

Endpoints implemented (all under https://graph.facebook.com/{version}):
  - POST /{phone_number_id}/calls          initiate / pre_accept / accept / reject / terminate
  - POST /{phone_number_id}/messages       call_permission_request type
  - GET  /{phone_number_id}/call_permissions?user_wa_id=...
  - GET  /{phone_number_id}/settings/calling
  - POST /{phone_number_id}/settings/calling
  - GET  /{phone_number_id}?fields=...     connectivity test

This client is deliberately thin: it forwards bodies as-is so future fields
work without code changes, and it returns structured (status, body) tuples
for the caller to surface to the MCP layer.
"""

from __future__ import annotations

import os
from dataclasses import dataclass
from typing import Any, Optional

import requests


WHATSAPP_BRIDGE_URL = os.environ.get("WHATSAPP_BRIDGE_URL", "http://localhost:8080")
GRAPH_API_BASE = os.environ.get("WHATSAPP_GRAPH_API_BASE", "https://graph.facebook.com")
DEFAULT_TENANT_SLUG = os.environ.get("WHATSAPP_DEFAULT_TENANT", "default")
REQUEST_TIMEOUT = float(os.environ.get("WHATSAPP_CLOUD_API_TIMEOUT", "30"))


class CloudAPIError(Exception):
    """Raised when the Graph API responds with a non-2xx or returns an error envelope."""

    def __init__(self, message: str, status_code: int = 0, body: Any = None):
        super().__init__(message)
        self.status_code = status_code
        self.body = body


class TenantNotConfigured(CloudAPIError):
    """Raised when the requested tenant is missing required credentials."""


@dataclass
class TenantConfig:
    slug: str
    name: str
    phone_number_id: str
    waba_id: str
    access_token: str
    graph_api_version: str
    business_display_name: str
    is_active: bool

    def require_initialized(self) -> None:
        missing = []
        if not self.access_token:
            missing.append("access_token")
        if not self.phone_number_id:
            missing.append("phone_number_id")
        if missing:
            raise TenantNotConfigured(
                f"Tenant '{self.slug}' is missing required fields: {', '.join(missing)}. "
                f"Open the admin panel at {WHATSAPP_BRIDGE_URL}/admin to configure it."
            )
        if not self.is_active:
            raise TenantNotConfigured(f"Tenant '{self.slug}' is marked inactive.")


def _bridge_url(path: str) -> str:
    return WHATSAPP_BRIDGE_URL.rstrip("/") + path


def get_tenant(slug: Optional[str] = None) -> TenantConfig:
    """Fetch tenant config from the bridge. Slug defaults to WHATSAPP_DEFAULT_TENANT."""
    target_slug = (slug or DEFAULT_TENANT_SLUG).strip().lower()
    if not target_slug:
        raise CloudAPIError("Tenant slug is required (or set WHATSAPP_DEFAULT_TENANT).")
    try:
        resp = requests.get(_bridge_url(f"/api/tenants/{target_slug}"), timeout=REQUEST_TIMEOUT)
    except requests.RequestException as e:
        raise CloudAPIError(
            f"Could not reach WhatsApp bridge at {WHATSAPP_BRIDGE_URL}: {e}. "
            f"Is whatsapp-bridge running?"
        ) from e
    if resp.status_code == 404:
        raise TenantNotConfigured(
            f"Tenant '{target_slug}' not found. Create it at {WHATSAPP_BRIDGE_URL}/admin."
        )
    if resp.status_code != 200:
        raise CloudAPIError(
            f"Bridge returned {resp.status_code} fetching tenant '{target_slug}': {resp.text}",
            status_code=resp.status_code,
        )
    data = resp.json()
    return TenantConfig(
        slug=data["slug"],
        name=data.get("name", ""),
        phone_number_id=data.get("phone_number_id", "") or "",
        waba_id=data.get("waba_id", "") or "",
        access_token=data.get("access_token", "") or "",
        graph_api_version=data.get("graph_api_version") or "v22.0",
        business_display_name=data.get("business_display_name", "") or "",
        is_active=bool(data.get("is_active", True)),
    )


def list_tenants() -> list[dict[str, Any]]:
    """Return all tenants from the bridge (secrets redacted)."""
    try:
        resp = requests.get(_bridge_url("/api/tenants"), timeout=REQUEST_TIMEOUT)
    except requests.RequestException as e:
        raise CloudAPIError(f"Could not reach bridge at {WHATSAPP_BRIDGE_URL}: {e}") from e
    if resp.status_code != 200:
        raise CloudAPIError(f"Bridge returned {resp.status_code}: {resp.text}", resp.status_code)
    return resp.json() or []


def _request(method: str, tenant: TenantConfig, path: str, *,
             params: Optional[dict] = None, json_body: Optional[dict] = None) -> dict[str, Any]:
    tenant.require_initialized()
    url = f"{GRAPH_API_BASE}/{tenant.graph_api_version}{path}"
    headers = {
        "Authorization": f"Bearer {tenant.access_token}",
        "Content-Type": "application/json",
    }
    try:
        resp = requests.request(method, url, headers=headers, params=params, json=json_body, timeout=REQUEST_TIMEOUT)
    except requests.RequestException as e:
        raise CloudAPIError(f"Network error talking to Graph API: {e}") from e
    body: Any
    try:
        body = resp.json()
    except ValueError:
        body = {"raw": resp.text}
    if resp.status_code >= 400:
        err = body.get("error", {}) if isinstance(body, dict) else {}
        msg = err.get("message") or body if isinstance(body, dict) else resp.text
        raise CloudAPIError(
            f"Graph API {method} {path} failed [{resp.status_code}]: {msg}",
            status_code=resp.status_code,
            body=body,
        )
    return body if isinstance(body, dict) else {"data": body}


# ---------- Calls endpoint actions ----------

def initiate_call(tenant: TenantConfig, to: str, sdp: Optional[str] = None, sdp_type: str = "offer",
                  biz_opaque_callback_data: Optional[str] = None) -> dict[str, Any]:
    """Business-initiated outbound call. `to` is the recipient WA ID (E.164 without +).

    SDP is optional — if your media gateway negotiates after Meta returns its
    own SDP offer (the "two-leg" pattern), pass sdp=None. Otherwise provide
    your offer SDP and Meta will respond with an answer.
    """
    body: dict[str, Any] = {
        "messaging_product": "whatsapp",
        "to": to,
        "action": "connect",
    }
    if sdp:
        body["session"] = {"sdp_type": sdp_type, "sdp": sdp}
    if biz_opaque_callback_data:
        body["biz_opaque_callback_data"] = biz_opaque_callback_data
    return _request("POST", tenant, f"/{tenant.phone_number_id}/calls", json_body=body)


def pre_accept_call(tenant: TenantConfig, call_id: str, sdp: str, sdp_type: str = "answer") -> dict[str, Any]:
    body = {
        "messaging_product": "whatsapp",
        "call_id": call_id,
        "action": "pre_accept",
        "session": {"sdp_type": sdp_type, "sdp": sdp},
    }
    return _request("POST", tenant, f"/{tenant.phone_number_id}/calls", json_body=body)


def accept_call(tenant: TenantConfig, call_id: str, sdp: str, sdp_type: str = "answer") -> dict[str, Any]:
    body = {
        "messaging_product": "whatsapp",
        "call_id": call_id,
        "action": "accept",
        "session": {"sdp_type": sdp_type, "sdp": sdp},
    }
    return _request("POST", tenant, f"/{tenant.phone_number_id}/calls", json_body=body)


def reject_call(tenant: TenantConfig, call_id: str) -> dict[str, Any]:
    body = {
        "messaging_product": "whatsapp",
        "call_id": call_id,
        "action": "reject",
    }
    return _request("POST", tenant, f"/{tenant.phone_number_id}/calls", json_body=body)


def terminate_call(tenant: TenantConfig, call_id: str) -> dict[str, Any]:
    body = {
        "messaging_product": "whatsapp",
        "call_id": call_id,
        "action": "terminate",
    }
    return _request("POST", tenant, f"/{tenant.phone_number_id}/calls", json_body=body)


# ---------- Permissions ----------

def send_call_permission_request(tenant: TenantConfig, to: str) -> dict[str, Any]:
    """Send a user-facing call_permission_request message asking the customer to
    accept business-initiated calls."""
    body = {
        "messaging_product": "whatsapp",
        "recipient_type": "individual",
        "to": to,
        "type": "call_permission_request",
    }
    return _request("POST", tenant, f"/{tenant.phone_number_id}/messages", json_body=body)


def get_call_permission_state(tenant: TenantConfig, user_wa_id: str) -> dict[str, Any]:
    return _request(
        "GET",
        tenant,
        f"/{tenant.phone_number_id}/call_permissions",
        params={"user_wa_id": user_wa_id},
    )


# ---------- Settings ----------

def get_calling_settings(tenant: TenantConfig) -> dict[str, Any]:
    return _request("GET", tenant, f"/{tenant.phone_number_id}/settings/calling")


def update_calling_settings(tenant: TenantConfig, settings: dict[str, Any]) -> dict[str, Any]:
    """settings is the full calling settings object: enable, callback URLs,
    call hours, SIP config, etc. Forwarded as-is to Graph API."""
    return _request("POST", tenant, f"/{tenant.phone_number_id}/settings/calling", json_body=settings)


# ---------- Connectivity probe ----------

def ping(tenant: TenantConfig) -> dict[str, Any]:
    return _request(
        "GET",
        tenant,
        f"/{tenant.phone_number_id}",
        params={"fields": "display_phone_number,verified_name,quality_rating"},
    )
