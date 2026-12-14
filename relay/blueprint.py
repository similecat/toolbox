"""Flask Blueprint for Reverse-Channel RPC (relay) through the web server.

Caller-facing routes (authenticated like other /api routes):
  POST /peer/v1/proxy/worker/<worker_id>/<operation>
  POST /peer/v1/proxy/service/<service_type>/<operation>

Worker-facing routes (registered worker lease headers required):
  GET  /api/services/relay/poll?wait_sec=25
  POST /api/services/relay/result
  GET  /api/services/relay/stats   (admin)
"""
from __future__ import annotations

import base64
from typing import Any, Callable, Dict, Optional, Tuple

from flask import Blueprint, Response, g, jsonify, request

from service_discovery import get_service_store, verify_request_worker
from service_discovery.store import ServiceAdmissionError, validate_service_type

from .relay_router import (
    DEFAULT_MAX_BODY_BYTES,
    DEFAULT_MAX_QUEUED_PER_WORKER,
    DEFAULT_POLL_WAIT_SEC,
    MAX_RELAY_TIMEOUT_SEC,
    RelayError,
    RelayRouter,
)


def _json_no_store(data: Any, status_code: int = 200) -> Response:
    resp = jsonify(data)
    resp.status_code = status_code
    resp.headers["Cache-Control"] = "no-store, no-cache, must-revalidate, private"
    resp.headers["Pragma"] = "no-cache"
    resp.headers["Expires"] = "0"
    resp.headers["X-Content-Type-Options"] = "nosniff"
    return resp


def _set_no_store(resp: Response) -> Response:
    resp.headers["Cache-Control"] = "no-store, no-cache, must-revalidate, private"
    resp.headers["Pragma"] = "no-cache"
    resp.headers["Expires"] = "0"
    resp.headers["X-Content-Type-Options"] = "nosniff"
    return resp


def _b64(value: Optional[str]) -> bytes:
    if not value:
        return b""
    try:
        return base64.b64decode(str(value), validate=True)
    except Exception as exc:
        raise RelayError(f"Invalid base64 body encoding: {exc}", status_code=400) from exc


def _worker_caller_identity() -> Tuple[str, str]:
    return (
        str(request.headers.get("X-Worker-Id") or "").strip(),
        str(request.headers.get("X-Service-Type") or "").strip(),
    )


def create_relay_blueprint(
    *,
    relay_router: Optional[RelayRouter] = None,
    validate_csrf: Callable[[], bool],
) -> Blueprint:
    bp = Blueprint("relay_rpc", __name__)
    router = relay_router or RelayRouter(start_sweeper=True)

    @bp.record_once
    def _attach_router(state) -> None:  # type: ignore[misc]
        state.app.extensions["relay_router"] = router
        router.start_sweeper()

    @bp.errorhandler(RelayError)
    def _handle_relay_error(err: RelayError) -> Response:
        return _json_no_store(
            {"error": str(err), "code": err.code, "relay": True}, err.status_code
        )

    @bp.errorhandler(ServiceAdmissionError)
    def _handle_admission_error(err: ServiceAdmissionError) -> Response:
        return _json_no_store(
            {
                "error": err.message,
                "code": err.code,
                "register_endpoint": "/api/services/register",
            },
            err.status_code,
        )

    def _require_relay_caller_auth() -> Optional[Response]:
        """Caller side: any identity accepted by the global gate (API key, session,
        or registered worker headers) may relay; re-checked here so the blueprint
        stays self-contained."""
        if (
            getattr(g, "is_api_authenticated", False)
            or getattr(g, "current_user", None) is not None
            or getattr(g, "current_worker", None) is not None
        ):
            return None
        return _json_no_store(
            {"error": "Authentication required to relay RPC calls"}, 401
        )

    # ============================================================
    # Worker-facing relay endpoints
    # ============================================================

    @bp.route("/api/services/relay/poll", methods=["GET"])
    def api_relay_poll():
        try:
            verify_request_worker()
        except ServiceAdmissionError as err:
            return _json_no_store(
                {
                    "error": err.message,
                    "code": err.code,
                    "register_endpoint": "/api/services/register",
                },
                err.status_code,
            )
        worker_view = getattr(g, "current_worker", None) or {}
        wid = str(worker_view.get("worker_id") or request.headers.get("X-Worker-Id") or "").strip()
        try:
            wait_sec = float(request.args.get("wait_sec") or DEFAULT_POLL_WAIT_SEC)
        except ValueError:
            wait_sec = DEFAULT_POLL_WAIT_SEC
        batch = router.poll(wid, wait_sec=wait_sec)
        if not batch:
            return _json_no_store({"requests": []}, 200)
        payload = {
            "requests": [
                {
                    "request_id": req.request_id,
                    "worker_id": req.worker_id,
                    "operation": req.operation,
                    "timeout_ms": int(max(0, req.deadline - router._clock()) * 1000),
                    "headers": req.headers,
                    "body_b64": base64.b64encode(req.body).decode("ascii"),
                    "caller": {
                        "worker_id": req.caller_worker_id,
                        "service_type": req.caller_service_type,
                    },
                }
                for req in batch
            ]
        }
        return _json_no_store(payload, 200)

    @bp.route("/api/services/relay/result", methods=["POST"])
    def api_relay_result():
        try:
            verify_request_worker()
        except ServiceAdmissionError as err:
            return _json_no_store(
                {
                    "error": err.message,
                    "code": err.code,
                    "register_endpoint": "/api/services/register",
                },
                err.status_code,
            )
        data = request.get_json(silent=True)
        if not isinstance(data, dict) or not isinstance(data.get("results"), list):
            return _json_no_store({"error": "Body must be an object with a 'results' array"}, 400)

        accepted = 0
        unknown = 0
        for item in data["results"][:64]:
            if not isinstance(item, dict):
                unknown += 1
                continue
            rid = str(item.get("request_id") or "")
            body = _b64(item.get("body_b64"))
            try:
                status_code = int(item.get("status_code", 200))
            except (TypeError, ValueError):
                status_code = 500
            ok = router.complete(
                rid,
                status_code,
                body,
                content_type=str(item.get("content_type") or "application/octet-stream"),
                headers={
                    str(k): str(v)
                    for k, v in (item.get("headers") or {}).items()
                    if isinstance(k, str)
                },
            )
            if ok:
                accepted += 1
            else:
                unknown += 1
        return _json_no_store({"ok": True, "accepted": accepted, "unknown": unknown}, 200)

    @bp.route("/api/services/relay/stats", methods=["GET"])
    def api_relay_stats():
        if not (getattr(g, "current_user", None) or {}).get("is_admin"):
            return _json_no_store({"error": "Forbidden: Admin privileges required"}, 403)
        return _json_no_store(router.queue_stats(), 200)

    # ============================================================
    # Caller-facing relay RPC entry points
    # ============================================================

    def _relay_call(
        worker_id: Optional[str],
        service_type: Optional[str],
        operation: str,
        *,
        body: bytes,
        timeout_sec: float,
        caller_worker_id: str,
        caller_service_type: str,
    ) -> Response:
        from flask import current_app

        with current_app.app_context():
            store = get_service_store()
            op = str(operation or "").strip()
            if not op or "/" in op or ".." in op:
                return _json_no_store({"error": "Invalid relay operation name"}, 400)

            # Relay requires a live outbound connection: the worker must have a
            # recent heartbeat (healthy), even if it advertises no endpoints (NAT).
            if worker_id:
                detail = store.get_worker_detail(worker_id)
                if detail is None:
                    return _json_no_store(
                        {"error": f"Worker '{worker_id}' is not registered with Service Discovery"},
                        404,
                    )
                view = detail.get("worker") or {}
                if view.get("health_status") != "healthy":
                    return _json_no_store(
                        {
                            "error": f"Worker '{worker_id}' is not healthy "
                            f"({view.get('health_status')}); relay requires a live outbound connection",
                            "code": "relay_target_unhealthy",
                        },
                        503,
                    )
                target_ids = [worker_id]
            else:
                stype = validate_service_type(service_type or "")
                peer_result = store.discover_service_peers(stype, exclude_worker_id=caller_worker_id or None)
                peers = peer_result.get("peers") if isinstance(peer_result, dict) else peer_result
                if not peers:
                    return _json_no_store(
                        {
                            "error": f"No healthy registered worker available for service '{stype}'",
                            "code": "relay_no_peers",
                        },
                        503,
                    )
                target_ids = [str(p["worker_id"]) for p in peers]

            # Try healthy targets in ranked order; a successful relay (any worker
            # HTTP status, including 4xx from the operation itself) is returned as-is.
            last_error: Optional[Response] = None
            for wid in target_ids[:4]:
                try:
                    req = router.submit(
                        wid,
                        op,
                        body,
                        {"content-type": "application/json"},
                        timeout_sec=timeout_sec,
                        caller_worker_id=caller_worker_id,
                        caller_service_type=caller_service_type,
                    )
                    # Bound the wait by the request deadline (plus a small
                    # postback margin) instead of a fixed 5s slack, so long
                    # generations are not cut short while the caller still has
                    # budget left.
                    resp = router.await_response(req, timeout=timeout_sec + 10.0)
                except RelayError as err:
                    if err.status_code in (400, 413):
                        raise
                    last_error = _json_no_store(
                        {"error": str(err), "code": err.code, "relay": True, "worker_id": wid},
                        err.status_code,
                    )
                    continue
                out = Response(resp.body, status=resp.status_code)
                out.headers["Content-Type"] = resp.content_type
                out.headers["X-Relay-Worker-Id"] = wid
                out.headers["X-Relay-Transport"] = "relay"
                return _set_no_store(out)

            if last_error is not None:
                return last_error
            return _json_no_store({"error": "Relay call failed", "code": "relay_error"}, 502)

    def _read_call_body() -> bytes:
        if request.data:
            if len(request.data) > router.max_body_bytes:
                raise RelayError(
                    f"Relay request body exceeds {router.max_body_bytes} bytes", status_code=413
                )
            return request.get_data(cache=False)
        return b""

    def _relay_timeout_sec() -> float:
        raw = request.args.get("timeout")
        if raw is None:
            raw = request.headers.get("X-Relay-Timeout")
        if raw is None:
            return 120.0
        try:
            return max(1.0, min(MAX_RELAY_TIMEOUT_SEC, float(raw)))
        except ValueError:
            return 120.0

    @bp.route("/peer/v1/proxy/worker/<worker_id>/<operation>", methods=["POST"])
    def relay_proxy_to_worker(worker_id: str, operation: str):
        auth_err = _require_relay_caller_auth()
        if auth_err is not None:
            return auth_err
        caller_wid, caller_stype = _worker_caller_identity()
        return _relay_call(
            worker_id,
            None,
            operation,
            body=_read_call_body(),
            timeout_sec=_relay_timeout_sec(),
            caller_worker_id=caller_wid,
            caller_service_type=caller_stype,
        )

    @bp.route("/peer/v1/proxy/service/<service_type>/<operation>", methods=["POST"])
    def relay_proxy_to_service(service_type: str, operation: str):
        auth_err = _require_relay_caller_auth()
        if auth_err is not None:
            return auth_err
        caller_wid, caller_stype = _worker_caller_identity()
        return _relay_call(
            None,
            service_type,
            operation,
            body=_read_call_body(),
            timeout_sec=_relay_timeout_sec(),
            caller_worker_id=caller_wid,
            caller_service_type=caller_stype,
        )

    return bp