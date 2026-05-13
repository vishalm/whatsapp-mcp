import os
from pathlib import Path
from typing import List, Dict, Any, Optional

# Load .env from repo root (one level above this file's parent) if present.
# Silently does nothing if python-dotenv is not installed (dev fallback).
try:
    from dotenv import load_dotenv
    _repo_root = Path(__file__).resolve().parent.parent
    for candidate in (_repo_root / ".env", Path.cwd() / ".env"):
        if candidate.exists():
            load_dotenv(candidate, override=False)
            break
except Exception:
    pass

from mcp.server.fastmcp import FastMCP
from whatsapp import (
    search_contacts as whatsapp_search_contacts,
    list_messages as whatsapp_list_messages,
    list_chats as whatsapp_list_chats,
    get_chat as whatsapp_get_chat,
    get_direct_chat_by_contact as whatsapp_get_direct_chat_by_contact,
    get_contact_chats as whatsapp_get_contact_chats,
    get_last_interaction as whatsapp_get_last_interaction,
    get_message_context as whatsapp_get_message_context,
    send_message as whatsapp_send_message,
    send_file as whatsapp_send_file,
    send_audio_message as whatsapp_audio_voice_message,
    download_media as whatsapp_download_media,
)
import calling
import realtime_adapter
from cloud_api import CloudAPIError, TenantNotConfigured

# Initialize FastMCP server
mcp = FastMCP("whatsapp")


def _safe_call(fn, *args, **kwargs) -> Dict[str, Any]:
    """Run a callable, translate Cloud API errors into a structured MCP response."""
    try:
        result = fn(*args, **kwargs)
        return {"success": True, "data": result}
    except TenantNotConfigured as e:
        return {"success": False, "error": "tenant_not_configured", "message": str(e),
                "admin_url": calling.admin_url()}
    except CloudAPIError as e:
        return {"success": False, "error": "cloud_api_error", "message": str(e),
                "status_code": e.status_code, "body": e.body}
    except Exception as e:
        return {"success": False, "error": "unexpected", "message": f"{type(e).__name__}: {e}"}


_DEFAULT_TENANT_SLUG = os.environ.get("WHATSAPP_DEFAULT_TENANT", "default")


def _meter_send(service: str, units: float, reference: str = "") -> None:
    """Record metered usage. Non-fatal — never raise into the caller."""
    try:
        calling.record_usage(_DEFAULT_TENANT_SLUG, service, units, "message", reference)
    except Exception:
        pass

@mcp.tool()
def search_contacts(query: str) -> List[Dict[str, Any]]:
    """Search WhatsApp contacts by name or phone number.
    
    Args:
        query: Search term to match against contact names or phone numbers
    """
    contacts = whatsapp_search_contacts(query)
    return contacts

@mcp.tool()
def list_messages(
    after: Optional[str] = None,
    before: Optional[str] = None,
    sender_phone_number: Optional[str] = None,
    chat_jid: Optional[str] = None,
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_context: bool = True,
    context_before: int = 1,
    context_after: int = 1
) -> List[Dict[str, Any]]:
    """Get WhatsApp messages matching specified criteria with optional context.
    
    Args:
        after: Optional ISO-8601 formatted string to only return messages after this date
        before: Optional ISO-8601 formatted string to only return messages before this date
        sender_phone_number: Optional phone number to filter messages by sender
        chat_jid: Optional chat JID to filter messages by chat
        query: Optional search term to filter messages by content
        limit: Maximum number of messages to return (default 20)
        page: Page number for pagination (default 0)
        include_context: Whether to include messages before and after matches (default True)
        context_before: Number of messages to include before each match (default 1)
        context_after: Number of messages to include after each match (default 1)
    """
    messages = whatsapp_list_messages(
        after=after,
        before=before,
        sender_phone_number=sender_phone_number,
        chat_jid=chat_jid,
        query=query,
        limit=limit,
        page=page,
        include_context=include_context,
        context_before=context_before,
        context_after=context_after
    )
    return messages

@mcp.tool()
def list_chats(
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active"
) -> List[Dict[str, Any]]:
    """Get WhatsApp chats matching specified criteria.
    
    Args:
        query: Optional search term to filter chats by name or JID
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
        include_last_message: Whether to include the last message in each chat (default True)
        sort_by: Field to sort results by, either "last_active" or "name" (default "last_active")
    """
    chats = whatsapp_list_chats(
        query=query,
        limit=limit,
        page=page,
        include_last_message=include_last_message,
        sort_by=sort_by
    )
    return chats

@mcp.tool()
def get_chat(chat_jid: str, include_last_message: bool = True) -> Dict[str, Any]:
    """Get WhatsApp chat metadata by JID.
    
    Args:
        chat_jid: The JID of the chat to retrieve
        include_last_message: Whether to include the last message (default True)
    """
    chat = whatsapp_get_chat(chat_jid, include_last_message)
    return chat

@mcp.tool()
def get_direct_chat_by_contact(sender_phone_number: str) -> Dict[str, Any]:
    """Get WhatsApp chat metadata by sender phone number.
    
    Args:
        sender_phone_number: The phone number to search for
    """
    chat = whatsapp_get_direct_chat_by_contact(sender_phone_number)
    return chat

@mcp.tool()
def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> List[Dict[str, Any]]:
    """Get all WhatsApp chats involving the contact.
    
    Args:
        jid: The contact's JID to search for
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
    """
    chats = whatsapp_get_contact_chats(jid, limit, page)
    return chats

@mcp.tool()
def get_last_interaction(jid: str) -> str:
    """Get most recent WhatsApp message involving the contact.
    
    Args:
        jid: The JID of the contact to search for
    """
    message = whatsapp_get_last_interaction(jid)
    return message

@mcp.tool()
def get_message_context(
    message_id: str,
    before: int = 5,
    after: int = 5
) -> Dict[str, Any]:
    """Get context around a specific WhatsApp message.
    
    Args:
        message_id: The ID of the message to get context for
        before: Number of messages to include before the target message (default 5)
        after: Number of messages to include after the target message (default 5)
    """
    context = whatsapp_get_message_context(message_id, before, after)
    return context

@mcp.tool()
def send_message(
    recipient: str,
    message: str
) -> Dict[str, Any]:
    """Send a WhatsApp message to a person or group. For group chats use the JID.

    Args:
        recipient: The recipient - either a phone number with country code but no + or other symbols,
                 or a JID (e.g., "123456789@s.whatsapp.net" or a group JID like "123456789@g.us")
        message: The message text to send
    
    Returns:
        A dictionary containing success status and a status message
    """
    # Validate input
    if not recipient:
        return {
            "success": False,
            "message": "Recipient must be provided"
        }
    
    # Call the whatsapp_send_message function with the unified recipient parameter
    success, status_message = whatsapp_send_message(recipient, message)
    if success:
        _meter_send("whatsapp_text_message", 1, f"msg:{recipient}")
    return {
        "success": success,
        "message": status_message
    }

@mcp.tool()
def send_file(recipient: str, media_path: str) -> Dict[str, Any]:
    """Send a file such as a picture, raw audio, video or document via WhatsApp to the specified recipient. For group messages use the JID.
    
    Args:
        recipient: The recipient - either a phone number with country code but no + or other symbols,
                 or a JID (e.g., "123456789@s.whatsapp.net" or a group JID like "123456789@g.us")
        media_path: The absolute path to the media file to send (image, video, document)
    
    Returns:
        A dictionary containing success status and a status message
    """
    
    # Call the whatsapp_send_file function
    success, status_message = whatsapp_send_file(recipient, media_path)
    if success:
        _meter_send("whatsapp_text_message", 1, f"file:{recipient}")
    return {
        "success": success,
        "message": status_message
    }

@mcp.tool()
def send_audio_message(recipient: str, media_path: str) -> Dict[str, Any]:
    """Send any audio file as a WhatsApp audio message to the specified recipient. For group messages use the JID. If it errors due to ffmpeg not being installed, use send_file instead.
    
    Args:
        recipient: The recipient - either a phone number with country code but no + or other symbols,
                 or a JID (e.g., "123456789@s.whatsapp.net" or a group JID like "123456789@g.us")
        media_path: The absolute path to the audio file to send (will be converted to Opus .ogg if it's not a .ogg file)
    
    Returns:
        A dictionary containing success status and a status message
    """
    success, status_message = whatsapp_audio_voice_message(recipient, media_path)
    if success:
        _meter_send("whatsapp_text_message", 1, f"audio:{recipient}")
    return {
        "success": success,
        "message": status_message
    }

@mcp.tool()
def download_media(message_id: str, chat_jid: str) -> Dict[str, Any]:
    """Download media from a WhatsApp message and get the local file path.
    
    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message
    
    Returns:
        A dictionary containing success status, a status message, and the file path if successful
    """
    file_path = whatsapp_download_media(message_id, chat_jid)
    
    if file_path:
        return {
            "success": True,
            "message": "Media downloaded successfully",
            "file_path": file_path
        }
    else:
        return {
            "success": False,
            "message": "Failed to download media"
        }

# ============================================================================
# WhatsApp Business Cloud API Calling — multi-tenant
# ============================================================================
# These tools target the Meta Cloud API (NOT personal WhatsApp via whatsmeow).
# Each tool accepts an optional `tenant` slug. If omitted, the server uses
# WHATSAPP_DEFAULT_TENANT (default "default"). Configure tenants in the admin
# panel served by the bridge at http://localhost:8080/admin.


@mcp.tool()
def list_whatsapp_tenants() -> Dict[str, Any]:
    """List all configured WhatsApp Business Cloud API tenants (multi-tenant).

    Returns each tenant's slug, name, phone_number_id, graph_api_version, and
    active status. Secrets are redacted. Use this to discover which tenants
    exist before calling other Cloud API tools.
    """
    return _safe_call(calling.list_tenants)


@mcp.tool()
def ping_whatsapp_tenant(tenant: Optional[str] = None) -> Dict[str, Any]:
    """Validate a tenant's Graph API credentials by fetching its phone number metadata.

    Args:
        tenant: Tenant slug (optional, defaults to WHATSAPP_DEFAULT_TENANT).
    """
    return _safe_call(calling.ping_tenant, tenant)


@mcp.tool()
def get_admin_url() -> Dict[str, Any]:
    """Return the URL of the human-facing tenant config page on the bridge."""
    return {"success": True, "url": calling.admin_url()}


@mcp.tool()
def initiate_call(
    to: str,
    sdp: Optional[str] = None,
    sdp_type: str = "offer",
    biz_opaque_callback_data: Optional[str] = None,
    tenant: Optional[str] = None,
) -> Dict[str, Any]:
    """Place a business-initiated WhatsApp Cloud API call.

    Args:
        to: Recipient WhatsApp ID (E.164 phone number, no leading +).
        sdp: Optional SDP offer from your media gateway. Pass None to let Meta
             initiate signaling and respond with its own SDP offer (two-leg).
        sdp_type: 'offer' (default) or 'answer'.
        biz_opaque_callback_data: Optional opaque tag echoed back in webhook
             events. Use it to correlate the call with your own session/job ID.
        tenant: Tenant slug; defaults to WHATSAPP_DEFAULT_TENANT.

    Returns the Graph API response with call_id and any negotiated session SDP.
    """
    return _safe_call(calling.initiate_call, to, sdp=sdp, sdp_type=sdp_type,
                      biz_opaque_callback_data=biz_opaque_callback_data, tenant=tenant)


@mcp.tool()
def initiate_call_smart(
    to: str,
    sdp: Optional[str] = None,
    sdp_type: str = "offer",
    biz_opaque_callback_data: Optional[str] = None,
    request_permission_if_missing: bool = True,
    tenant: Optional[str] = None,
) -> Dict[str, Any]:
    """Initiate a call with permission guardrails.

    Checks call_permissions first. If the user has not granted permission and
    request_permission_if_missing is True, sends a call_permission_request
    instead and returns without placing the call. Otherwise (permission OK,
    or request_permission_if_missing=False) places the call directly.

    Use this when the LLM should be safe-by-default about cold outbound calls.
    """
    return _safe_call(
        calling.initiate_call_smart,
        to,
        sdp=sdp,
        sdp_type=sdp_type,
        biz_opaque_callback_data=biz_opaque_callback_data,
        request_permission_if_missing=request_permission_if_missing,
        tenant=tenant,
    )


@mcp.tool()
def pre_accept_call(call_id: str, sdp: str, sdp_type: str = "answer",
                    tenant: Optional[str] = None) -> Dict[str, Any]:
    """Pre-accept an inbound call (reserves media path before the user picks up).

    Args:
        call_id: The Cloud API call ID from the inbound `connect` webhook.
        sdp: SDP answer from your media gateway.
        sdp_type: 'answer' (default).
        tenant: Tenant slug; defaults to WHATSAPP_DEFAULT_TENANT.
    """
    return _safe_call(calling.pre_accept_call, call_id, sdp, sdp_type=sdp_type, tenant=tenant)


@mcp.tool()
def accept_call(call_id: str, sdp: str, sdp_type: str = "answer",
                tenant: Optional[str] = None) -> Dict[str, Any]:
    """Accept an inbound call with the given SDP answer."""
    return _safe_call(calling.accept_call, call_id, sdp, sdp_type=sdp_type, tenant=tenant)


@mcp.tool()
def reject_call(call_id: str, tenant: Optional[str] = None) -> Dict[str, Any]:
    """Reject an inbound call without answering."""
    return _safe_call(calling.reject_call, call_id, tenant=tenant)


@mcp.tool()
def terminate_call(call_id: str, tenant: Optional[str] = None) -> Dict[str, Any]:
    """End an active call."""
    return _safe_call(calling.terminate_call, call_id, tenant=tenant)


@mcp.tool()
def request_call_permission(to: str, tenant: Optional[str] = None) -> Dict[str, Any]:
    """Send a call_permission_request message to a user, prompting them to allow
    business-initiated calls."""
    return _safe_call(calling.request_call_permission, to, tenant=tenant)


@mcp.tool()
def get_call_permission(user_wa_id: str, tenant: Optional[str] = None) -> Dict[str, Any]:
    """Get a user's current call-permission state for this tenant.

    Returns both the live Graph API result and the locally cached state from
    the most recent permission_update webhook (if any).
    """
    return _safe_call(calling.get_call_permission, user_wa_id, tenant=tenant)


@mcp.tool()
def get_calling_settings(tenant: Optional[str] = None) -> Dict[str, Any]:
    """Fetch the tenant's calling settings (enable flag, callback URL,
    SIP config, call hours)."""
    return _safe_call(calling.get_calling_settings, tenant=tenant)


@mcp.tool()
def update_calling_settings(settings: Dict[str, Any], tenant: Optional[str] = None) -> Dict[str, Any]:
    """Update the tenant's calling settings.

    Args:
        settings: Full settings object — pass exactly what the Graph API expects.
                  Common keys: status ('ENABLED'/'DISABLED'), call_icon_visibility,
                  callback_permission_status, call_hours, sip.
        tenant: Tenant slug; defaults to WHATSAPP_DEFAULT_TENANT.
    """
    return _safe_call(calling.update_calling_settings, settings, tenant=tenant)


@mcp.tool()
def list_calls(tenant: Optional[str] = None, limit: int = 50) -> Dict[str, Any]:
    """List recent calls from the bridge's local history.

    Args:
        tenant: Filter to a specific tenant slug. Omit for all tenants.
        limit: Max rows to return (1-500, default 50).
    """
    return _safe_call(calling.list_calls, tenant=tenant, limit=limit)


@mcp.tool()
def get_call(call_id: str) -> Dict[str, Any]:
    """Get a single call's most recent state from local history."""
    return _safe_call(calling.get_call, call_id)


@mcp.tool()
def get_call_events(call_id: str) -> Dict[str, Any]:
    """Get the chronological list of webhook events received for a call."""
    return _safe_call(calling.get_call_events, call_id)


# ============================================================================
# Wallet + billing — super easy prepaid model
# ============================================================================
# One balance per tenant, in cents. Top up in bundles ($10 / $25 / $100).
# Every metered event (a sent message, a call minute, an AI agent minute)
# debits the wallet automatically. Full ledger visible to humans in /admin.


@mcp.tool()
def get_wallet(tenant: Optional[str] = None) -> Dict[str, Any]:
    """Get the current wallet balance and usage rollup for a tenant.

    Returns:
        balance_cents + balance_display, plus usage_today and usage_30d
        broken down by service (whatsapp_text_message, whatsapp_call_minute,
        openai_realtime_minute). Also returns coverage_estimate: how many
        more units of each service the current balance buys.

    Args:
        tenant: Tenant slug; defaults to WHATSAPP_DEFAULT_TENANT.
    """
    return _safe_call(calling.get_wallet, tenant)


@mcp.tool()
def top_up_wallet(amount_cents: int, memo: str = "MCP-initiated top-up",
                  tenant: Optional[str] = None) -> Dict[str, Any]:
    """Add credit to a tenant's wallet. Returns new balance.

    Args:
        amount_cents: Credit amount in cents (e.g. 1000 = $10).
        memo: Optional memo recorded with the transaction.
        tenant: Tenant slug; defaults to WHATSAPP_DEFAULT_TENANT.
    """
    return _safe_call(calling.top_up_wallet, amount_cents, memo, tenant=tenant)


@mcp.tool()
def list_wallet_transactions(tenant: Optional[str] = None) -> Dict[str, Any]:
    """List the most recent wallet transactions for a tenant (last 200)."""
    return _safe_call(calling.list_wallet_transactions, tenant)


# ============================================================================
# AI voice agent — OpenAI Realtime API adapter
# ============================================================================
# Bridges WhatsApp Cloud API calls to an AI voice agent. Requires a media
# gateway (e.g. FreeSWITCH bridge) listening at WHATSAPP_MEDIA_BRIDGE_URL —
# the adapter forwards the control message there. Set OPENAI_API_KEY to enable.


@mcp.tool()
def answer_with_ai_agent(
    call_id: str,
    system_prompt: str,
    voice: str = "alloy",
    model: Optional[str] = None,
    tenant: Optional[str] = None,
) -> Dict[str, Any]:
    """Route an inbound call's audio through OpenAI Realtime API.

    Args:
        call_id: The Cloud API call ID from a 'call_connect' webhook event.
        system_prompt: The AI agent's persona and instructions.
        voice: OpenAI Realtime voice (alloy / echo / fable / onyx / nova / shimmer).
        model: Realtime model override (defaults to OPENAI_REALTIME_MODEL env).
        tenant: Tenant slug; defaults to WHATSAPP_DEFAULT_TENANT.

    Returns: a dict with mode='preview' if no media bridge is configured
    (the adapter records intent but no audio flows). With WHATSAPP_MEDIA_BRIDGE_URL
    set, it forwards the session to your media gateway.

    Cost: usage is recorded under 'openai_realtime_minute' as audio flows.
    """
    return _safe_call(realtime_adapter.answer_with_ai_agent,
                      call_id, system_prompt, voice, model, tenant)


@mcp.tool()
def get_ai_session(call_id: str) -> Dict[str, Any]:
    """Get the status of an AI agent session for a call (if any)."""
    s = realtime_adapter.session_for(call_id)
    if not s:
        return {"success": True, "data": None, "message": "No active AI session for that call"}
    return {"success": True, "data": s}


if __name__ == "__main__":
    # Initialize and run the server
    mcp.run(transport='stdio')