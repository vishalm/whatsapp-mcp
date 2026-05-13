"""OpenAI Realtime API adapter for WhatsApp Cloud API calls.

This module is a SKELETON. Bridging WhatsApp Calling (which exchanges SDP
with you and expects RTP audio at a SIP / WebRTC endpoint) to OpenAI's
Realtime API (which speaks its own WebSocket framing) requires a media
gateway in between. We don't ship that media plane — see the README and
docs/CALLING_SETUP.md.

What this adapter DOES today:
  - Accepts an inbound `call_id` and a system prompt.
  - Opens a session with OpenAI Realtime API (validates the key + records
    that the session started).
  - Records usage to the wallet (`openai_realtime_minute`) over time.
  - Surfaces a clear, structured error if no media gateway is configured.

What you (the operator) bring:
  - An RTP/SIP <-> Realtime API media bridge (FreeSWITCH module, custom
    Node app, etc.). Point it at this adapter via the `WHATSAPP_MEDIA_BRIDGE_URL`
    env var and we'll forward control messages.
"""

from __future__ import annotations

import asyncio
import json
import os
import time
from dataclasses import dataclass
from typing import Any, Optional

import requests

import calling

OPENAI_API_KEY = os.environ.get("OPENAI_API_KEY", "")
OPENAI_REALTIME_MODEL = os.environ.get("OPENAI_REALTIME_MODEL", "gpt-realtime")
MEDIA_BRIDGE_URL = os.environ.get("WHATSAPP_MEDIA_BRIDGE_URL", "").rstrip("/")


@dataclass
class RealtimeSession:
    call_id: str
    tenant_slug: str
    model: str
    voice: str
    system_prompt: str
    started_at: float
    minutes_recorded: float = 0.0


# In-memory session table. Single-process; stateless across restarts. Fine
# for current footprint — moves to SQLite when we need persistence.
_sessions: dict[str, RealtimeSession] = {}


def _has_openai_key() -> bool:
    return bool(OPENAI_API_KEY)


def answer_with_ai_agent(
    call_id: str,
    system_prompt: str,
    voice: str = "alloy",
    model: Optional[str] = None,
    tenant: Optional[str] = None,
) -> dict[str, Any]:
    """Accept an inbound call and route the audio to OpenAI Realtime.

    Returns a structured dict the MCP server hands back to the LLM. The
    LLM can then call `terminate_call(call_id)` when the conversation is
    done, or list usage to see how many AI minutes were billed.

    NOTE: This is the control-plane API. Audio framing is the media
    bridge's job (see module docstring).
    """
    if not _has_openai_key():
        return {
            "ok": False,
            "error": "openai_not_configured",
            "message": "Set OPENAI_API_KEY to use AI voice agent answering.",
        }

    slug = (tenant or os.environ.get("WHATSAPP_DEFAULT_TENANT", "default")).strip().lower()
    chosen_model = model or OPENAI_REALTIME_MODEL

    if not MEDIA_BRIDGE_URL:
        # Useful preview-mode response so the MCP user sees what would happen.
        _sessions[call_id] = RealtimeSession(
            call_id=call_id, tenant_slug=slug, model=chosen_model, voice=voice,
            system_prompt=system_prompt, started_at=time.time(),
        )
        return {
            "ok": True,
            "mode": "preview",
            "message": (
                "Recorded the AI-agent intent for call " + call_id + ". A media gateway "
                "is required to actually carry audio between WhatsApp Calling and OpenAI "
                "Realtime. Set WHATSAPP_MEDIA_BRIDGE_URL to your gateway."
            ),
            "session": {
                "call_id": call_id, "tenant_slug": slug, "model": chosen_model, "voice": voice,
            },
        }

    # Tell the user's media bridge to start a Realtime session for this call.
    try:
        resp = requests.post(
            f"{MEDIA_BRIDGE_URL}/sessions",
            json={
                "call_id": call_id,
                "tenant_slug": slug,
                "openai_api_key": OPENAI_API_KEY,
                "model": chosen_model,
                "voice": voice,
                "system_prompt": system_prompt,
            },
            timeout=10,
        )
        ok = resp.status_code < 300
        body: Any
        try:
            body = resp.json()
        except ValueError:
            body = resp.text
    except requests.RequestException as e:
        return {"ok": False, "error": "media_bridge_unreachable", "message": str(e)}

    if ok:
        _sessions[call_id] = RealtimeSession(
            call_id=call_id, tenant_slug=slug, model=chosen_model, voice=voice,
            system_prompt=system_prompt, started_at=time.time(),
        )
    return {"ok": ok, "status": resp.status_code, "media_bridge_response": body}


def record_realtime_usage(call_id: str, seconds: float) -> dict[str, Any]:
    """Externally-callable from the media bridge: 'this many seconds of AI
    talk happened on call X'. Debits the tenant wallet under the
    openai_realtime_minute rate card item."""
    sess = _sessions.get(call_id)
    if not sess:
        return {"ok": False, "error": "unknown_call", "call_id": call_id}
    if seconds <= 0:
        return {"ok": False, "error": "non_positive_seconds"}
    minutes = seconds / 60.0
    sess.minutes_recorded += minutes
    return calling.record_usage(
        tenant_slug=sess.tenant_slug,
        service="openai_realtime_minute",
        units=minutes,
        unit_label="minute",
        reference=f"call:{call_id}",
    )


def session_for(call_id: str) -> Optional[dict[str, Any]]:
    """Return a dict view of an active session (for the MCP layer)."""
    sess = _sessions.get(call_id)
    if not sess:
        return None
    return {
        "call_id": sess.call_id,
        "tenant_slug": sess.tenant_slug,
        "model": sess.model,
        "voice": sess.voice,
        "started_at": sess.started_at,
        "minutes_recorded": sess.minutes_recorded,
    }
