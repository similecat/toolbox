"""Server-side relay RPC client.

Used by server-hosted tools (epub quiz service, chat tool) to invoke operations
on NAT-bound workers through the web server's relay endpoints
(/peer/v1/proxy/worker|service/...) with the shared service API key.
"""
from __future__ import annotations

import json
import urllib.error
import urllib.parse
import urllib.request
from typing import Any, Dict, List, Optional

from service_discovery import get_service_store
from service_discovery.store import ROUTABLE_PEER_STATUSES


class RelayClientError(RuntimeError):
    """Raised when a relay RPC call fails."""

    def __init__(self, message: str, *, status_code: int = 502, code: str = "relay_error") -> None:
        super().__init__(message)
        self.status_code = status_code
        self.code = code


def _candidate_workers(service_type: str, capability: Optional[str], model: Optional[str]) -> List[str]:
    from flask import current_app, has_app_context

    try:
        # current_app is bound whenever a request context exists; outside any
        # context (in-process WSGI dispatch, tests) fall back to the app object.
        app_obj = current_app._get_current_object()
    except RuntimeError:
        import app as app_module

        app_obj = app_module.app

    with app_obj.app_context():
        store = get_service_store()
        result = store.discover_service_peers(
            service_type,
            capability=capability,
            model=model,
        )
        workers: List[str] = []
        for peer in result.get("peers", []):
            if peer.get("health_status") != "healthy":
                continue
            if peer.get("worker_status") not in ROUTABLE_PEER_STATUSES:
                continue
            workers.append(str(peer["worker_id"]))
        return workers


class RelayClient:
    """Calls peer operations through the local web server's relay proxy routes."""

    def __init__(
        self,
        *,
        server_url: str,
        api_key: str,
        verify_ssl: bool = False,
        ca_cert: Optional[str] = None,
        timeout: float = 120.0,
        wsgi_app: Any = None,
    ) -> None:
        import ssl

        parsed = urllib.parse.urlparse(server_url.rstrip("/"))
        if parsed.scheme not in ("http", "https") or not parsed.hostname:
            raise ValueError(f"Invalid server URL: {server_url!r}")
        self.base_url = server_url.rstrip("/")
        self.api_key = api_key.strip()
        self.timeout = max(1.0, float(timeout))
        self._wsgi_app = wsgi_app
        self._ssl_context = None
        if parsed.scheme == "https":
            if verify_ssl or ca_cert:
                self._ssl_context = ssl.create_default_context(cafile=ca_cert)
            else:
                self._ssl_context = ssl._create_unverified_context()

    def _probe_auth_wsgi(self, body: bytes) -> Tuple[int, str]:
        """Send an empty relay call in-process; return (status_code, code).

        Used to fail fast on an invalid API key before peer discovery. The
        probe targets a syntactically valid (but nonexistent) service type so
        the request passes routing and fails at peer discovery (503) with a
        valid key, or at the auth gate (401) with a bad key.
        """
        import io

        try:
            from werkzeug.test import Client as WerkzeugClient
            from werkzeug.wrappers import Response as WerkzeugResponse
        except ImportError:
            from werkzeug.test import Client as WerkzeugClient  # type: ignore[no-redef]
            from werkzeug.wrappers import Response as WerkzeugResponse  # type: ignore[no-redef]

        environ_overrides = {
            "REQUEST_METHOD": "POST",
            "CONTENT_TYPE": "application/json",
            "CONTENT_LENGTH": str(len(body)),
            "HTTP_X_API_KEY": self.api_key,
            "wsgi.url_scheme": "http",
        }
        client = WerkzeugClient(self._wsgi_app, WerkzeugResponse)
        resp = client.post(
            "/peer/v1/proxy/service/__probe__/__probe__",
            data=io.BytesIO(body),
            environ_overrides=environ_overrides,
        )
        code = ""
        if resp.status_code >= 400:
            try:
                code = str(json.loads(resp.get_data().decode("utf-8", errors="replace")).get("code") or "")
            except Exception:
                code = ""
        return resp.status_code, code

    def _probe_auth_http(self, body: bytes) -> int:
        """Send an empty relay call over HTTP; return the status code (0 on error)."""
        url = f"{self.base_url}/peer/v1/proxy/service/__probe__/__probe__"
        headers = {
            "Content-Type": "application/json",
            "X-API-Key": self.api_key,
            "User-Agent": "ToolboxRelayClient/1.0",
        }
        req = urllib.request.Request(url, data=body, headers=headers, method="POST")
        try:
            with urllib.request.urlopen(req, timeout=min(10.0, self.timeout), context=self._ssl_context) as resp:
                return resp.status
        except urllib.error.HTTPError as http_err:
            return http_err.code
        except Exception:
            return 0

    def _post(self, subpath: str, body: bytes, *, timeout: float) -> Dict[str, Any]:
        if self._wsgi_app is not None:
            return self._post_wsgi(subpath, body, timeout=timeout)
        url = f"{self.base_url}{subpath}"
        headers = {
            "Content-Type": "application/json",
            "Accept": "application/json",
            "X-API-Key": self.api_key,
            "User-Agent": "ToolboxRelayClient/1.0",
        }
        req = urllib.request.Request(url, data=body, headers=headers, method="POST")
        try:
            with urllib.request.urlopen(req, timeout=timeout, context=self._ssl_context) as resp:
                return json.loads(resp.read().decode("utf-8", errors="replace"))
        except urllib.error.HTTPError as http_err:
            err_body = http_err.read().decode("utf-8", errors="replace")[:400]
            try:
                parsed_err = json.loads(err_body)
                err_msg = str(parsed_err.get("error") or err_body)
                code = str(parsed_err.get("code") or "relay_error")
            except Exception:
                err_msg = err_body
                code = "relay_error"
            raise RelayClientError(
                f"Relay HTTP {http_err.code}: {err_msg}",
                status_code=http_err.code,
                code=code,
            ) from http_err
        except Exception as exc:
            raise RelayClientError(
                f"Relay network failure ({url}): {type(exc).__name__}: {exc}"
            ) from exc

    def _post_wsgi(self, subpath: str, body: bytes, *, timeout: float) -> Dict[str, Any]:
        """Dispatch the relay call in-process through the WSGI app (no network).

        Used when the relay client runs inside the same Flask process as the
        relay endpoints; avoids re-terminating TLS on the public port.
        """
        import io

        try:
            from werkzeug.test import Client as WerkzeugClient
            from werkzeug.wrappers import Response as WerkzeugResponse
        except ImportError:
            from werkzeug.test import Client as WerkzeugClient  # type: ignore[no-redef]
            from werkzeug.wrappers import Response as WerkzeugResponse  # type: ignore[no-redef]

        environ_overrides = {
            "REQUEST_METHOD": "POST",
            "CONTENT_TYPE": "application/json",
            "CONTENT_LENGTH": str(len(body)),
            "HTTP_X_API_KEY": self.api_key,
            "wsgi.url_scheme": "http",
        }
        parsed = urllib.parse.urlparse(subpath)
        client = WerkzeugClient(self._wsgi_app, WerkzeugResponse)
        try:
            resp = client.post(
                parsed.path,
                query_string=parsed.query,
                data=io.BytesIO(body),
                environ_overrides=environ_overrides,
            )
        except Exception as exc:
            raise RelayClientError(
                f"Relay in-process dispatch failed: {type(exc).__name__}: {exc}"
            ) from exc
        raw = resp.get_data()
        if resp.status_code >= 400:
            err_body = raw.decode("utf-8", errors="replace")[:400]
            try:
                parsed_err = json.loads(err_body)
                err_msg = str(parsed_err.get("error") or err_body)
                code = str(parsed_err.get("code") or "relay_error")
            except Exception:
                err_msg = err_body
                code = "relay_error"
            raise RelayClientError(
                f"Relay HTTP {resp.status_code}: {err_msg}",
                status_code=resp.status_code,
                code=code,
            )
        try:
            return json.loads(raw.decode("utf-8", errors="replace"))
        except Exception as exc:
            raise RelayClientError(
                f"Relay response was not JSON: {type(exc).__name__}: {exc}"
            ) from exc

    def relay_call(
        self,
        service_type: str,
        operation: str,
        body: Dict[str, Any],
        *,
        capability: Optional[str] = None,
        model: Optional[str] = None,
        timeout: Optional[float] = None,
    ) -> Any:
        """Route an operation to a healthy worker of `service_type` through the relay.

        Raises RelayClientError when no healthy worker exists or the relay call fails.
        """
        stype = str(service_type or "").strip().lower()
        op = str(operation or "").strip()
        if not stype or not op:
            raise RelayClientError("service_type and operation are required", status_code=400)

        # Fail fast on auth before touching peer discovery: an invalid key
        # must surface as 401, not as a misleading 503 relay_no_peers.
        probe_body = b"{}"
        if self._wsgi_app is not None:
            status, _code = self._probe_auth_wsgi(probe_body)
        else:
            status = self._probe_auth_http(probe_body)
        if status == 401:
            raise RelayClientError(
                "Relay authentication failed: the shared service API key is invalid",
                status_code=401,
                code="relay_unauthorized",
            )

        workers = _candidate_workers(stype, capability, model)
        if not workers:
            raise RelayClientError(
                f"No healthy registered worker available for service '{stype}'",
                status_code=503,
                code="relay_no_peers",
            )

        payload = json.dumps(body, separators=(",", ":")).encode("utf-8")
        timeout_sec = max(1.0, float(timeout or self.timeout))
        qs = urllib.parse.urlencode({"timeout": int(timeout_sec)})
        last_error: Optional[RelayClientError] = None
        for wid in workers[:4]:
            subpath = f"/peer/v1/proxy/worker/{urllib.parse.quote(wid)}/{urllib.parse.quote(op)}?{qs}"
            try:
                return self._post(subpath, payload, timeout=timeout_sec + 15.0)
            except RelayClientError as err:
                last_error = err
                if 400 <= err.status_code < 500 and err.status_code not in (408, 429):
                    raise
        raise last_error or RelayClientError(
            f"All relay targets failed for service '{stype}'", status_code=503
        )

    def relay_chat(
        self,
        service_type: str,
        chat_body: Dict[str, Any],
        *,
        capability: Optional[str] = None,
        timeout: Optional[float] = None,
    ) -> Dict[str, Any]:
        """Convenience: relay an OpenAI chat-completions request to `proxy_chat`."""
        return self.relay_call(
            service_type,
            "proxy_chat",
            chat_body,
            capability=capability,
            timeout=timeout,
        )