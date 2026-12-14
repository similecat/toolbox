"""ChatGPT-like chat tool: conversations persisted on the web server, LLM responses
obtained by reverse-channel relay RPC to llm-worker peers behind NAT."""
from __future__ import annotations

import secrets
import uuid
from typing import Any, Callable, Dict, List, Optional

from flask import (
    Blueprint,
    Response,
    current_app,
    g,
    jsonify,
    redirect,
    render_template,
    request,
    session as flask_session,
)

import db as job_db
from service_discovery import get_service_store

LLM_WORKER_SERVICE_TYPE = "llm-worker"
MAX_HISTORY_MESSAGES = 60
MAX_MESSAGE_CHARS = 32_000


class _ChatApiError(Exception):
    def __init__(self, status_code: int, message: str) -> None:
        super().__init__(message)
        self.status_code = status_code
        self.message = message


def _set_no_store(resp: Response) -> Response:
    resp.headers["Cache-Control"] = "no-store, no-cache, must-revalidate, private"
    resp.headers["Pragma"] = "no-cache"
    resp.headers["Expires"] = "0"
    resp.headers["X-Content-Type-Options"] = "nosniff"
    return resp


def _json_no_store(data: Any, status_code: int = 200) -> Response:
    resp = jsonify(data)
    resp.status_code = status_code
    return _set_no_store(resp)


def _get_relay_client():
    return current_app.extensions.get("relay_client")


def _require_session_user() -> Optional[Response]:
    if getattr(g, "current_user", None) is None:
        return _json_no_store({"error": "Authentication required"}, 401)
    return None


def create_chat_blueprint(*, validate_csrf: Callable[[], bool]) -> Blueprint:
    bp = Blueprint("chat_tool", __name__)

    @bp.errorhandler(_ChatApiError)
    def _handle_chat_api_error(err: _ChatApiError) -> Response:
        return _json_no_store({"error": err.message}, err.status_code)

    def _require_csrf() -> Optional[Response]:
        if request.method in ("GET", "HEAD", "OPTIONS"):
            return None
        if getattr(g, "is_api_authenticated", False):
            return None
        if not validate_csrf():
            return _json_no_store({"error": "Invalid or missing CSRF token"}, 403)
        return None

    def _read_json() -> Dict[str, Any]:
        data = request.get_json(silent=True)
        if data is None:
            if not request.data:
                return {}
            raise _ChatApiError(400, "Invalid JSON request body")
        if not isinstance(data, dict):
            raise _ChatApiError(400, "JSON body must be an object")
        return data

    def _owned_session(session_id: str) -> Dict[str, Any]:
        user = getattr(g, "current_user", None)
        if user is None:
            raise _ChatApiError(401, "Authentication required")
        session_row = job_db.get_chat_session(session_id)
        if not session_row:
            raise _ChatApiError(404, "Chat session not found")
        if not user.get("is_admin") and int(session_row["user_id"]) != int(user["id"]):
            raise _ChatApiError(403, "Forbidden: chat session belongs to another user")
        return session_row

    def _available_models() -> List[Dict[str, Any]]:
        """Live model list across healthy llm-worker peers (capabilities.models)."""
        store = get_service_store()
        result = store.discover_service_peers(LLM_WORKER_SERVICE_TYPE)
        models: List[Dict[str, Any]] = []
        seen = set()
        for peer in result.get("peers", []):
            caps = peer.get("capabilities") or {}
            for item in caps.get("models") or []:
                if isinstance(item, dict):
                    name = str(item.get("name") or "").strip()
                    if name and name not in seen:
                        seen.add(name)
                        models.append({"name": name, "worker_id": peer["worker_id"]})
        return models

    def _relay_chat_completion(
        model: str,
        messages: List[Dict[str, str]],
        *,
        timeout_sec: float = 300.0,
    ) -> Dict[str, Any]:
        client = _get_relay_client()
        if client is None:
            raise _ChatApiError(503, "Relay RPC client is not available on this server")
        # Long generations (large max_tokens / slow backends) need a generous
        # ceiling; the relay router clamps to its own 900s maximum.
        body: Dict[str, Any] = {
            "model": model,
            "messages": messages,
            "stream": False,
            "timeout": int(timeout_sec),
        }
        payload = client.relay_chat(
            LLM_WORKER_SERVICE_TYPE,
            body,
            capability=(f"model:{model}" if model else None),
            timeout=timeout_sec,
        )
        if not isinstance(payload, dict):
            raise _ChatApiError(502, f"LLM worker returned a non-JSON payload ({type(payload).__name__})")
        if payload.get("error"):
            raise _ChatApiError(502, f"LLM worker error: {payload['error']}")
        return payload

    # ============================================================
    # Webpage
    # ============================================================

    @bp.route("/chat")
    def chat_page():
        if getattr(g, "current_user", None) is None:
            from flask import url_for

            next_path = request.full_path.rstrip("?")
            return _set_no_store(redirect(url_for("login", next=next_path)))
        token = flask_session.get("_csrf_token")
        if not token:
            token = secrets.token_hex(24)
            flask_session["_csrf_token"] = token
        resp = Response(render_template("chat.html", csrf_token=token), mimetype="text/html")
        return _set_no_store(resp)

    # ============================================================
    # Models API
    # ============================================================

    @bp.route("/api/chat/models", methods=["GET"])
    def chat_models():
        auth_err = _require_session_user()
        if auth_err is not None:
            return auth_err
        return _json_no_store({"models": _available_models()}, 200)

    # ============================================================
    # Sessions API
    # ============================================================

    @bp.route("/api/chat/sessions", methods=["GET", "POST"])
    def chat_sessions():
        auth_err = _require_session_user()
        if auth_err is not None:
            return auth_err

        if request.method == "GET":
            return _json_no_store({"sessions": job_db.list_chat_sessions(g.current_user["id"])}, 200)

        csrf_err = _require_csrf()
        if csrf_err is not None:
            return csrf_err
        body = _read_json()
        title = str(body.get("title") or "New chat").strip()[:200] or "New chat"
        model = str(body.get("model") or "").strip()[:128]
        system_prompt = str(body.get("system_prompt") or "").strip()[:4000]
        session_row = job_db.create_chat_session(
            str(uuid.uuid4()), int(g.current_user["id"]), title=title, model=model, system_prompt=system_prompt
        )
        return _json_no_store({"session": session_row}, 201)

    @bp.route("/api/chat/sessions/<session_id>", methods=["GET", "DELETE"])
    def chat_session_detail(session_id: str):
        auth_err = _require_session_user()
        if auth_err is not None:
            return auth_err

        if request.method == "DELETE":
            csrf_err = _require_csrf()
            if csrf_err is not None:
                return csrf_err
            _owned_session(session_id)
            job_db.delete_chat_session(session_id)
            return _json_no_store({"deleted": True}, 200)

        row = _owned_session(session_id)
        return _json_no_store(
            {"session": row, "messages": job_db.list_chat_messages(session_id)}, 200
        )

    # ============================================================
    # Messaging (relay RPC to llm-worker peers)
    # ============================================================

    @bp.route("/api/chat/sessions/<session_id>/messages", methods=["POST"])
    def chat_send_message(session_id: str):
        auth_err = _require_session_user()
        if auth_err is not None:
            return auth_err
        csrf_err = _require_csrf()
        if csrf_err is not None:
            return csrf_err

        row = _owned_session(session_id)
        body = _read_json()
        content = str(body.get("content") or "").strip()
        if not content:
            raise _ChatApiError(400, "Message content is required")
        if len(content) > MAX_MESSAGE_CHARS:
            raise _ChatApiError(400, f"Message exceeds {MAX_MESSAGE_CHARS} characters")

        model = str(body.get("model") or row.get("model") or "").strip()
        system_prompt = str(body.get("system_prompt") or row.get("system_prompt") or "").strip()
        if body.get("model") is not None:
            job_db.update_chat_session(session_id, model=model or None)

        job_db.add_chat_message(session_id, "user", content)

        # Build the OpenAI-style message window: system prompt + recent history.
        history = job_db.list_chat_messages(session_id)
        messages: List[Dict[str, str]] = []
        if system_prompt:
            messages.append({"role": "system", "content": system_prompt})
        for msg in history[-MAX_HISTORY_MESSAGES:]:
            if msg["role"] in ("user", "assistant") and msg["content"]:
                messages.append({"role": msg["role"], "content": msg["content"]})

        if not model:
            models = _available_models()
            if not models:
                job_db.add_chat_message(session_id, "assistant", "", error="no_healthy_llm_worker")
                raise _ChatApiError(
                    503,
                    "No healthy llm-worker is registered; start an LLM worker with relay enabled "
                    "or specify a model once workers are online.",
                )
            model = models[0]["name"]

        try:
            payload = _relay_chat_completion(model, messages)
        except _ChatApiError:
            job_db.add_chat_message(session_id, "assistant", "", error="relay_failed")
            raise
        except Exception as exc:
            job_db.add_chat_message(session_id, "assistant", "", error=str(exc)[:512])
            raise _ChatApiError(502, f"Relay LLM call failed: {exc}") from exc

        try:
            answer = str(payload["choices"][0]["message"]["content"] or "")
        except (KeyError, IndexError, TypeError) as exc:
            job_db.add_chat_message(session_id, "assistant", "", error="malformed_llm_response")
            raise _ChatApiError(502, f"Malformed LLM response: {exc}") from exc

        saved = job_db.add_chat_message(session_id, "assistant", answer, model=model)

        if not row.get("title") or row.get("title") == "New chat":
            job_db.update_chat_session(session_id, title=content[:60])

        return _json_no_store(
            {
                "message": saved,
                "model": model,
                "session": job_db.get_chat_session(session_id),
            },
            201,
        )

    return bp