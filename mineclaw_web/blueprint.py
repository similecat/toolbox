"""Flask blueprint for the Mineclaw web UI, relay proxy API, SSE notifications, and artifact bridge."""
from __future__ import annotations

import datetime
import json
import os
import queue
import threading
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
    send_file,
    stream_with_context,
)

import db as job_db
from relay.client import RelayClientError
from service_discovery import get_service_store, require_registered_worker
from .artifacts import get_artifact, save_artifact_bytes

MINECLAW_SERVICE_TYPE = "mineclaw"

# Per-user SSE subscriber queues
_sse_lock = threading.Lock()
_sse_subscribers: Dict[int, List[queue.Queue]] = {}


def _publish_sse(user_id: int, event_name: str, payload: Dict[str, Any]) -> None:
    msg = f"event: {event_name}\ndata: {json.dumps(payload, ensure_ascii=False)}\n\n"
    with _sse_lock:
        queues = list(_sse_subscribers.get(int(user_id), []))
    for q in queues:
        try:
            q.put_nowait(msg)
        except queue.Full:
            pass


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


def create_mineclaw_blueprint(
    *,
    project_root: str,
    get_csrf_token: Callable[[], str],
    validate_csrf: Callable[[], bool],
) -> Blueprint:
    bp = Blueprint("mineclaw_web", __name__)

    def _require_user() -> Optional[Response]:
        if getattr(g, "current_user", None) is None:
            return _json_no_store({"error": "Authentication required"}, 401)
        return None

    def _require_csrf() -> Optional[Response]:
        if request.method in ("GET", "HEAD", "OPTIONS"):
            return None
        if getattr(g, "is_api_authenticated", False):
            return None
        if not validate_csrf():
            return _json_no_store({"error": "Invalid or missing CSRF token"}, 403)
        return None

    def _relay_call(operation: str, payload: Dict[str, Any], timeout: float = 120.0) -> Response:
        client = current_app.extensions.get("relay_client")
        if client is None:
            return _json_no_store({"error": "Relay client not initialized"}, 503)
        try:
            result = client.relay_call(MINECLAW_SERVICE_TYPE, operation, payload, timeout=timeout)
            return _json_no_store(result, 200)
        except RelayClientError as exc:
            return _json_no_store({"error": str(exc), "code": exc.code}, exc.status_code)
        except Exception as exc:
            return _json_no_store({"error": str(exc)}, 502)

    def _user_ctx() -> Dict[str, Any]:
        u = g.current_user
        return {
            "user_id": int(u["id"]),
            "user_email": str(u.get("email") or ""),
            "is_admin": bool(u.get("is_admin")),
        }

    # ------------------------------------------------------------------
    # Web Page
    # ------------------------------------------------------------------
    @bp.route("/mineclaw", methods=["GET"])
    def mineclaw_page():
        if getattr(g, "current_user", None) is None:
            return redirect("/login")
        return render_template(
            "mineclaw.html",
            csrf_token=get_csrf_token(),
            user=g.current_user,
        )

    # ------------------------------------------------------------------
    # Status
    # ------------------------------------------------------------------
    @bp.route("/api/mineclaw/status", methods=["GET"])
    def api_status():
        err = _require_user()
        if err:
            return err
        store = get_service_store()
        peers = store.discover_service_peers(MINECLAW_SERVICE_TYPE).get("peers", [])
        healthy = [p for p in peers if p.get("health_status") == "healthy"]
        return _json_no_store({
            "online": len(healthy) > 0,
            "workers": len(healthy),
            "peers": [{"worker_id": p.get("worker_id"), "worker_name": p.get("worker_name"), "status": p.get("worker_status")} for p in healthy],
        })

    # ------------------------------------------------------------------
    # Chat
    # ------------------------------------------------------------------
    @bp.route("/api/mineclaw/chat", methods=["POST"])
    def api_chat():
        err = _require_user() or _require_csrf()
        if err:
            return err
        body = request.get_json(silent=True) or {}
        payload = {**_user_ctx(), **body}
        return _relay_call("agent.chat", payload, timeout=300.0)

    # ------------------------------------------------------------------
    # Sessions
    # ------------------------------------------------------------------
    @bp.route("/api/mineclaw/sessions", methods=["GET", "POST"])
    def api_sessions():
        err = _require_user() or _require_csrf()
        if err:
            return err
        if request.method == "POST":
            body = request.get_json(silent=True) or {}
            return _relay_call("agent.sessions", {**_user_ctx(), "action": "create", "title": body.get("title", "")})
        return _relay_call("agent.sessions", {**_user_ctx(), "action": "list"})

    @bp.route("/api/mineclaw/sessions/<session_id>", methods=["GET", "DELETE"])
    def api_session_detail(session_id: str):
        err = _require_user() or _require_csrf()
        if err:
            return err
        action = "delete" if request.method == "DELETE" else "get"
        return _relay_call("agent.sessions", {**_user_ctx(), "action": action, "session_id": session_id})

    # ------------------------------------------------------------------
    # Jobs / Scheduler
    # ------------------------------------------------------------------
    @bp.route("/api/mineclaw/jobs", methods=["GET", "POST"])
    def api_jobs():
        err = _require_user() or _require_csrf()
        if err:
            return err
        if request.method == "POST":
            body = request.get_json(silent=True) or {}
            return _relay_call("agent.jobs", {**_user_ctx(), **body, "action": "create"})
        return _relay_call("agent.jobs", {**_user_ctx(), "action": "list"})

    @bp.route("/api/mineclaw/jobs/<job_id>", methods=["GET", "DELETE"])
    def api_job_detail(job_id: str):
        err = _require_user() or _require_csrf()
        if err:
            return err
        action = "delete" if request.method == "DELETE" else "get"
        return _relay_call("agent.jobs", {**_user_ctx(), "action": action, "job_id": job_id})

    @bp.route("/api/mineclaw/jobs/<job_id>/<action>", methods=["POST"])
    def api_job_action(job_id: str, action: str):
        err = _require_user() or _require_csrf()
        if err:
            return err
        if action not in ("pause", "resume", "cancel", "delete"):
            return _json_no_store({"error": "Invalid job action"}, 400)
        return _relay_call("agent.jobs", {**_user_ctx(), "action": action, "job_id": job_id})

    # ------------------------------------------------------------------
    # Reports
    # ------------------------------------------------------------------
    @bp.route("/api/mineclaw/reports", methods=["GET"])
    def api_reports():
        err = _require_user()
        if err:
            return err
        rtype = request.args.get("type", "")
        return _relay_call("agent.reports", {**_user_ctx(), "action": "list", "report_type": rtype})

    @bp.route("/api/mineclaw/reports/<report_id>", methods=["GET"])
    def api_report_detail(report_id: str):
        err = _require_user()
        if err:
            return err
        return _relay_call("agent.reports", {**_user_ctx(), "action": "get", "report_id": report_id})

    # ------------------------------------------------------------------
    # Skills
    # ------------------------------------------------------------------
    @bp.route("/api/mineclaw/skills", methods=["GET"])
    def api_skills_list():
        err = _require_user()
        if err:
            return err
        return _relay_call("agent.skills", {**_user_ctx(), "action": "list"})

    @bp.route("/api/mineclaw/skills/<action>", methods=["POST"])
    def api_skills_action(action: str):
        err = _require_user() or _require_csrf()
        if err:
            return err
        if action not in ("install", "update", "uninstall", "toggle"):
            return _json_no_store({"error": "Invalid skill action"}, 400)
        body = request.get_json(silent=True) or {}
        return _relay_call("agent.skills", {**_user_ctx(), **body, "action": action})

    # ------------------------------------------------------------------
    # Memory
    # ------------------------------------------------------------------
    @bp.route("/api/mineclaw/memory", methods=["GET", "POST"])
    def api_memory():
        err = _require_user() or _require_csrf()
        if err:
            return err
        if request.method == "POST":
            body = request.get_json(silent=True) or {}
            return _relay_call("agent.memory", {**_user_ctx(), **body, "action": "add"})
        q = request.args.get("q", "").strip()
        if q:
            return _relay_call("agent.memory", {**_user_ctx(), "action": "search", "query": q})
        return _relay_call("agent.memory", {**_user_ctx(), "action": "list"})

    @bp.route("/api/mineclaw/memory/<mem_id>", methods=["DELETE"])
    def api_memory_delete(mem_id: str):
        err = _require_user() or _require_csrf()
        if err:
            return err
        return _relay_call("agent.memory", {**_user_ctx(), "action": "delete", "id": mem_id})

    # ------------------------------------------------------------------
    # Config
    # ------------------------------------------------------------------
    @bp.route("/api/mineclaw/config", methods=["GET", "POST"])
    def api_config():
        err = _require_user() or _require_csrf()
        if err:
            return err
        if request.method == "POST":
            body = request.get_json(silent=True) or {}
            return _relay_call("agent.config", {**_user_ctx(), **body, "action": "set"})
        return _relay_call("agent.config", {**_user_ctx(), "action": "list"})

    @bp.route("/api/mineclaw/config/reset", methods=["POST"])
    def api_config_reset():
        err = _require_user() or _require_csrf()
        if err:
            return err
        body = request.get_json(silent=True) or {}
        return _relay_call("agent.config", {**_user_ctx(), **body, "action": "reset"})

    # ------------------------------------------------------------------
    # Web Notifications & SSE Stream
    # ------------------------------------------------------------------
    @bp.route("/api/mineclaw/notifications", methods=["GET"])
    def api_notifications_list():
        err = _require_user()
        if err:
            return err
        uid = int(g.current_user["id"])
        conn = job_db._get_conn()
        rows = conn.execute(
            "SELECT * FROM mineclaw_notifications WHERE user_id = ? ORDER BY created_at DESC LIMIT 50",
            (uid,),
        ).fetchall()
        items = []
        unread = 0
        for r in rows:
            d = dict(r)
            d["artifact_ids"] = json.loads(d.pop("artifact_ids_json", "[]") or "[]")
            d["urgent"] = bool(d["urgent"])
            d["is_read"] = bool(d["is_read"])
            if not d["is_read"]:
                unread += 1
            items.append(d)
        return _json_no_store({"notifications": items, "unread_count": unread})

    @bp.route("/api/mineclaw/notifications/<notif_id>/read", methods=["POST"])
    def api_notification_read(notif_id: str):
        err = _require_user() or _require_csrf()
        if err:
            return err
        uid = int(g.current_user["id"])
        conn = job_db._get_conn()
        conn.execute(
            "UPDATE mineclaw_notifications SET is_read = 1 WHERE id = ? AND user_id = ?",
            (notif_id, uid),
        )
        conn.commit()
        return _json_no_store({"ok": True})

    @bp.route("/api/mineclaw/notifications/read-all", methods=["POST"])
    def api_notifications_read_all():
        err = _require_user() or _require_csrf()
        if err:
            return err
        uid = int(g.current_user["id"])
        conn = job_db._get_conn()
        conn.execute("UPDATE mineclaw_notifications SET is_read = 1 WHERE user_id = ?", (uid,))
        conn.commit()
        return _json_no_store({"ok": True})

    @bp.route("/api/mineclaw/events", methods=["GET"])
    def api_sse_events():
        err = _require_user()
        if err:
            return err
        uid = int(g.current_user["id"])
        q: queue.Queue = queue.Queue(maxsize=32)
        with _sse_lock:
            _sse_subscribers.setdefault(uid, []).append(q)

        def generate():
            try:
                yield "event: connected\ndata: {\"ok\":true}\n\n"
                while True:
                    try:
                        msg = q.get(timeout=20)
                        yield msg
                    except queue.Empty:
                        yield ": keepalive\n\n"
            finally:
                with _sse_lock:
                    subs = _sse_subscribers.get(uid, [])
                    if q in subs:
                        subs.remove(q)

        resp = Response(stream_with_context(generate()), mimetype="text/event-stream")
        resp.headers["Cache-Control"] = "no-cache"
        resp.headers["X-Accel-Buffering"] = "no"
        return resp

    # ------------------------------------------------------------------
    # User Artifact Upload & Download
    # ------------------------------------------------------------------
    @bp.route("/api/mineclaw/artifacts", methods=["POST"])
    def api_artifact_upload():
        err = _require_user() or _require_csrf()
        if err:
            return err
        if "file" not in request.files:
            return _json_no_store({"error": "Missing multipart 'file'"}, 400)
        f = request.files["file"]
        data = f.read()
        try:
            meta = save_artifact_bytes(
                project_root=project_root,
                user_id=int(g.current_user["id"]),
                filename=f.filename or "upload.bin",
                content_type=f.mimetype or "application/octet-stream",
                data=data,
                source="user",
            )
        except ValueError as exc:
            return _json_no_store({"error": str(exc)}, 413)
        return _json_no_store({"artifact": meta}, 201)

    @bp.route("/api/mineclaw/artifacts/<artifact_id>", methods=["GET"])
    @bp.route("/api/mineclaw/artifacts/<artifact_id>/download", methods=["GET"])
    def api_artifact_download(artifact_id: str):
        err = _require_user()
        if err:
            return err
        meta = get_artifact(artifact_id)
        if not meta:
            return _json_no_store({"error": "Artifact not found"}, 404)
        u = g.current_user
        if not u.get("is_admin") and int(meta["user_id"]) != int(u["id"]):
            return _json_no_store({"error": "Forbidden"}, 403)
        if not os.path.isfile(meta["disk_path"]):
            return _json_no_store({"error": "Artifact file missing on disk"}, 404)
        resp = send_file(
            meta["disk_path"],
            mimetype=meta["content_type"],
            as_attachment=True,
            download_name=meta["filename"],
            conditional=True,
        )
        resp.headers["X-Content-Type-Options"] = "nosniff"
        return resp

    # ------------------------------------------------------------------
    # Worker-Authenticated Callbacks (Mineclaw Go -> Toolbox Web)
    # ------------------------------------------------------------------
    @bp.route("/api/mineclaw/worker/notify", methods=["POST"])
    @require_registered_worker(MINECLAW_SERVICE_TYPE)
    def worker_notify():
        body = request.get_json(silent=True) or {}
        uid = int(body.get("user_id") or 0)
        title = str(body.get("title") or "").strip()
        if uid <= 0 or not title:
            return _json_no_store({"error": "user_id and title are required"}, 400)
        notif_id = f"ntf_{uuid.uuid4().hex[:16]}"
        now = datetime.datetime.now(datetime.timezone.utc).isoformat()
        artifact_ids = body.get("artifact_ids") or []
        conn = job_db._get_conn()
        conn.execute(
            """
            INSERT INTO mineclaw_notifications
                (id, user_id, session_id, title, body, report_id, artifact_ids_json, urgent, is_read, created_at)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?)
            """,
            (
                notif_id,
                uid,
                str(body.get("session_id") or ""),
                title,
                str(body.get("body") or ""),
                str(body.get("report_id") or ""),
                json.dumps(artifact_ids),
                1 if body.get("urgent") else 0,
                now,
            ),
        )
        conn.commit()
        payload = {
            "id": notif_id,
            "user_id": uid,
            "session_id": str(body.get("session_id") or ""),
            "title": title,
            "body": str(body.get("body") or ""),
            "report_id": str(body.get("report_id") or ""),
            "artifact_ids": artifact_ids,
            "urgent": bool(body.get("urgent")),
            "is_read": False,
            "created_at": now,
        }
        _publish_sse(uid, "notification", payload)
        return _json_no_store({"ok": True, "notification": payload}, 201)

    @bp.route("/api/mineclaw/worker/artifacts", methods=["POST"])
    @require_registered_worker(MINECLAW_SERVICE_TYPE)
    def worker_artifact_upload():
        if "file" not in request.files:
            return _json_no_store({"error": "Missing multipart 'file'"}, 400)
        f = request.files["file"]
        uid = int(request.form.get("user_id") or 0)
        if uid <= 0:
            return _json_no_store({"error": "user_id is required"}, 400)
        art_id = request.form.get("artifact_id") or None
        try:
            meta = save_artifact_bytes(
                project_root=project_root,
                user_id=uid,
                filename=f.filename or "artifact.bin",
                content_type=f.mimetype or "application/octet-stream",
                data=f.read(),
                source="mineclaw",
                artifact_id=art_id,
            )
        except ValueError as exc:
            return _json_no_store({"error": str(exc)}, 413)
        return _json_no_store({"ok": True, "artifact_id": meta["id"], "artifact": meta}, 201)

    @bp.route("/api/mineclaw/worker/artifacts/<artifact_id>", methods=["GET", "HEAD"])
    @require_registered_worker(MINECLAW_SERVICE_TYPE)
    def worker_artifact_download(artifact_id: str):
        from urllib.parse import quote
        meta = get_artifact(artifact_id)
        if not meta or not os.path.isfile(meta["disk_path"]):
            return _json_no_store({"error": "Artifact not found"}, 404)
        resp = send_file(
            meta["disk_path"],
            mimetype=meta["content_type"],
            as_attachment=True,
            download_name=meta["filename"],
            conditional=True,
        )
        resp.headers["X-Artifact-Filename"] = quote(str(meta["filename"]), safe="._-")
        resp.headers["Accept-Ranges"] = "bytes"
        return resp

    return bp
