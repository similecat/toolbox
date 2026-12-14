"""Integration tests for the Reverse-Channel RPC relay (NAT traversal through the web server).

Covers:
  - RelayRouter unit behavior (submit/poll/complete, expiry reaping, queue caps)
  - Full loopback integration: an SDK worker registered with the live Flask app
    (no P2P server, simulating a NAT-bound machine) receiving relay RPC calls via
    POST /peer/v1/proxy/... and executing operations through its relay loop.
  - The chat tool API relaying messages to llm-worker peers.
"""
from __future__ import annotations

import os
import shutil
import sys
import tempfile
import threading
import time
import unittest

_TEST_DIR = tempfile.mkdtemp(prefix="toolbox_relay_test_")
os.environ.setdefault("TOOLBOX_DB_PATH", os.path.join(_TEST_DIR, "init_toolbox.db"))

import db as job_db  # noqa: E402
import app as toolbox_app  # noqa: E402
from relay import RelayError, RelayRouter  # noqa: E402
from relay.client import RelayClient  # noqa: E402

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "clients"))
from worker_sdk import ToolboxWorkerRuntime  # noqa: E402

BASE = "https://localhost"


class _AppContextTestClient:
    """Test client wrapper that keeps the Flask app context alive across calls.

    Werkzeug's test client releases the request context after each request, which
    breaks threads that share one client (relay long-poll + concurrent caller).
    """

    def __init__(self, app):
        self._client = app.test_client()
        self._ctx = app.test_request_context()
        self._ctx.push()

    def __getattr__(self, name):
        return getattr(self._client, name)


def tearDownModule():
    job_db.close_conn()
    shutil.rmtree(_TEST_DIR, ignore_errors=True)


class RelayRouterUnitTest(unittest.TestCase):
    def setUp(self) -> None:
        self.router = RelayRouter(clock=time.time)

    def tearDown(self) -> None:
        self.router.stop_sweeper()

    def test_submit_poll_complete_roundtrip(self) -> None:
        req = self.router.submit("w1", "proxy_chat", b'{"model":"m"}', timeout_sec=30.0)
        batch = self.router.poll("w1", wait_sec=0.2)
        self.assertEqual(len(batch), 1)
        self.assertEqual(batch[0].operation, "proxy_chat")
        self.assertEqual(batch[0].body, b'{"model":"m"}')
        ok = self.router.complete(req.request_id, 200, b'{"ok":1}', content_type="application/json")
        self.assertTrue(ok)
        resp = req.future.result(timeout=1.0)
        self.assertEqual(resp.status_code, 200)
        self.assertEqual(resp.body, b'{"ok":1}')
        # Second poll on an empty queue returns nothing quickly.
        self.assertEqual(self.router.poll("w1", wait_sec=0.2), [])

    def test_expired_request_reaped_with_timeout(self) -> None:
        clock_box = {"now": 1000.0}
        router = RelayRouter(clock=lambda: clock_box["now"])
        req = router.submit("w2", "op", b"", timeout_sec=5.0)
        clock_box["now"] += 10.0
        reaped = router.reap_expired()
        self.assertEqual(reaped, 1)
        with self.assertRaises(RelayError) as ctx:
            req.future.result(timeout=0.1)
        self.assertEqual(ctx.exception.status_code, 504)
        # Polling after reap finds nothing and never delivers the expired request.
        self.assertEqual(router.poll("w2", wait_sec=0.1), [])

    def test_queue_cap_and_body_cap(self) -> None:
        router = RelayRouter(max_queued_per_worker=2, max_body_bytes=16)
        router.submit("w3", "op", b"12345")
        router.submit("w3", "op", b"12345")
        with self.assertRaises(RelayError) as ctx:
            router.submit("w3", "op", b"12345")
        self.assertEqual(ctx.exception.status_code, 503)
        with self.assertRaises(RelayError) as ctx2:
            router.submit("w3", "op", b"x" * 17)
        self.assertEqual(ctx2.exception.status_code, 413)

    def test_complete_unknown_request(self) -> None:
        self.assertFalse(self.router.complete("does-not-exist", 200, b""))


class _RelayClientShim:
    """In-process stand-in for RelayClient: routes relay calls through the test
    client so chat/quiz code paths work without real loopback HTTP."""

    def __init__(self, test_case):
        self._tc = test_case

    def relay_chat(self, service_type, chat_body, *, capability=None, timeout=None):
        import json as _json

        resp = self._tc.client.post(
            f"/peer/v1/proxy/service/{service_type}/proxy_chat"
            f"?timeout={int(timeout or 30)}",
            data=_json.dumps(chat_body).encode("utf-8"),
            headers={**self._tc.api_headers, "Content-Type": "application/json"},
            base_url=BASE,
        )
        if resp.status_code >= 400:
            from relay.client import RelayClientError

            payload = resp.get_json() or {}
            raise RelayClientError(
                f"Relay HTTP {resp.status_code}: {payload.get('error', '')}",
                status_code=resp.status_code,
                code=str(payload.get("code") or "relay_error"),
            )
        return resp.get_json()


class RelayIntegrationTest(unittest.TestCase):
    """Live Flask app + SDK worker without a P2P server (NAT simulation)."""

    def setUp(self) -> None:
        job_db.close_conn()
        self.db_file = os.path.join(_TEST_DIR, f"relay_{self._testMethodName}.sqlite")
        job_db.DB_PATH = self.db_file
        job_db.init_db()
        # Force a fresh API key per test DB (setUp uses a per-test SQLite file).
        self.api_key = job_db.get_api_key()
        self.api_headers = {"X-API-Key": self.api_key}
        toolbox_app.app.config["TESTING"] = True
        toolbox_app.app.secret_key = job_db.get_setting("secret_key")
        self.client = _AppContextTestClient(toolbox_app.app)
        self._orig_relay_client = toolbox_app.app.extensions.get("relay_client")
        self._shim = _RelayClientShim(self)
        toolbox_app.app.extensions["relay_client"] = self._shim

    def tearDown(self) -> None:
        toolbox_app.app.extensions["relay_client"] = self._orig_relay_client
        job_db.close_conn()

    def _register_worker(self, client=None, with_endpoints: bool = False) -> dict:
        c = client or self.client
        endpoints: list = []
        if with_endpoints:
            # advertise a LAN endpoint so the worker counts as "routable" for
            # peer discovery (direct P2P would be tried first in production)
            endpoints = [{"protocol": "http", "host": "10.20.30.40", "port": 9600}]
        reg = c.post(
            "/api/services/register",
            json={
                "worker_id": "relay-llm-01",
                "worker_name": "Relay LLM Worker",
                "service_type": "llm-worker",
                "service_version": "1.0.0",
                "host_name": "nat-box-01",
                "os_info": "Linux 6.8",
                "endpoints": endpoints,
                "capabilities": {
                    "models": [{"name": "qwen4-35b-a3b", "slug": "qwen4-35b-a3b"}],
                    "operations": ["proxy_chat", "list_models"],
                    "transport": ["relay"],
                },
                "max_concurrency": 4,
                "heartbeat_interval": 30,
            },
            headers=self.api_headers,
            base_url=BASE,
        )
        self.assertEqual(reg.status_code, 200)
        return reg.get_json()

    def _login(self, client=None, email="relay-admin@example.com", password="RelayPass123!"):
        c = client or self.client
        job_db.add_allowed_email(email)
        resp = c.post(
            "/register",
            data={"email": email, "password": password, "confirm_password": password},
            base_url=BASE,
        )
        self.assertEqual(resp.status_code, 302)

    def _csrf_token(self) -> str:
        with self.client.session_transaction() as sess:
            token = sess.get("_csrf_token")
            if not token:
                import secrets as _secrets

                token = _secrets.token_hex(24)
                sess["_csrf_token"] = token
            return str(token)

    def test_relay_rpc_roundtrip_through_web_server(self) -> None:
        reg = self._register_worker(with_endpoints=True)
        lease = reg["worker_lease_token"]
        worker_headers = {
            "X-API-Key": self.api_key,
            "X-Worker-Id": "relay-llm-01",
            "X-Worker-Lease": lease,
            "X-Service-Type": "llm-worker",
        }

        # Poll returns the queued request once a caller submits via the proxy route.
        result_box: dict = {}

        def _caller() -> None:
            resp = self.client.post(
                "/peer/v1/proxy/worker/relay-llm-01/proxy_chat?timeout=20",
                data=b'{"model":"qwen4-35b-a3b","messages":[{"role":"user","content":"hi"}]}',
                headers={**self.api_headers, "Content-Type": "application/json"},
                base_url=BASE,
            )
            result_box["status"] = resp.status_code
            result_box["json"] = resp.get_json()
            result_box["headers"] = dict(resp.headers)

        def _worker_poll_loop() -> None:
            import base64

            deadline = time.time() + 20.0
            while time.time() < deadline:
                poll = self.client.get(
                    "/api/services/relay/poll?wait_sec=1", headers=worker_headers, base_url=BASE
                )
                self.assertEqual(poll.status_code, 200)
                batch = poll.get_json().get("requests") or []
                if not batch:
                    continue
                results = []
                for req in batch:
                    body = base64.b64decode(req["body_b64"])
                    import json as _json

                    payload = _json.loads(body)
                    answer = {
                        "choices": [
                            {"message": {"role": "assistant", "content": f"echo:{payload['messages'][-1]['content']}"}}
                        ]
                    }
                    results.append(
                        {
                            "request_id": req["request_id"],
                            "status_code": 200,
                            "content_type": "application/json",
                            "headers": {},
                            "body_b64": base64.b64encode(_json.dumps(answer).encode()).decode(),
                        }
                    )
                post = self.client.post(
                    "/api/services/relay/result",
                    json={"results": results},
                    headers=worker_headers,
                    base_url=BASE,
                )
                self.assertEqual(post.status_code, 200)
                if post.get_json().get("accepted"):
                    return

        caller_thread = threading.Thread(target=_caller, daemon=True)
        caller_thread.start()
        _worker_poll_loop()
        caller_thread.join(timeout=15)
        self.assertFalse(caller_thread.is_alive())

        self.assertEqual(result_box.get("status"), 200)
        self.assertEqual(
            result_box["json"]["choices"][0]["message"]["content"], "echo:hi"
        )
        self.assertEqual(result_box["headers"].get("X-Relay-Transport"), "relay")
        self.assertEqual(result_box["headers"].get("X-Relay-Worker-Id"), "relay-llm-01")

    def test_service_level_proxy_routes_and_auth(self) -> None:
        self._register_worker(with_endpoints=True)

        # Unauthenticated caller is rejected by the global gate.
        unauth = self.client.post(
            "/peer/v1/proxy/service/llm-worker/proxy_chat",
            data=b'{"model":"m"}',
            base_url=BASE,
        )
        self.assertEqual(unauth.status_code, 401)

        # Authenticated caller with no worker polling -> 504 relay timeout (short).
        resp = self.client.post(
            "/peer/v1/proxy/service/llm-worker/proxy_chat?timeout=2",
            data=b'{"model":"m"}',
            headers=self.api_headers,
            base_url=BASE,
        )
        self.assertEqual(resp.status_code, 504)
        self.assertEqual(resp.get_json()["code"], "relay_timeout")

    def test_unknown_worker_and_invalid_operation(self) -> None:
        missing = self.client.post(
            "/peer/v1/proxy/worker/no-such-worker/op?timeout=2",
            data=b"{}",
            headers=self.api_headers,
            base_url=BASE,
        )
        self.assertEqual(missing.status_code, 404)

    def test_sdk_worker_relay_loop_end_to_end(self) -> None:
        """Register a real ToolboxWorkerRuntime (no P2P server) and drive one
        synchronous relay poll/execute/postback cycle against the live app."""
        import base64
        import json as _json

        # Point the SDK control plane at the live test app via a WSGI shim.
        from werkzeug.test import Client as WerkzeugClient
        from werkzeug.wrappers import Response as WerkzeugResponse

        class _WsgiTransport:
            """Minimal adapter exposing .request() like _ControlPlaneClient."""

            def __init__(self, app, api_key: str):
                self._client = WerkzeugClient(app, WerkzeugResponse)
                self._key = api_key
                self.timeout = 10.0

            def request(self, method, subpath, payload=None, extra_headers=None):
                path, _, query = subpath.partition("?")
                qs = f"?{query}" if query else ""
                headers = dict(extra_headers or {})
                if "X-API-Key" not in headers:
                    headers["X-API-Key"] = self._key
                body = None
                if payload is not None:
                    body = _json.dumps(payload).encode("utf-8")
                    headers["Content-Type"] = "application/json"
                resp = self._client.open(
                    path + qs,
                    method=method,
                    data=body,
                    headers=headers,
                )
                resp_headers = {k.lower(): v for k, v in resp.headers}
                return resp.status_code, resp_headers, resp.get_data()

        transport = _WsgiTransport(toolbox_app.app, self.api_key)

        runtime = ToolboxWorkerRuntime(
            server_url=BASE,
            api_key=self.api_key,
            service_type="llm-worker",
            worker_id="relay-sdk-01",
            worker_name="SDK Relay Worker",
            capabilities={
                "models": [{"name": "qwen4-35b-a3b", "slug": "qwen4-35b-a3b", "api_style": "openai"}],
            },
            enable_p2p_server=False,
            enable_relay=True,
            quiet=True,
        )
        # The WSGI transport bypasses TLS; control-plane calls go through it.
        runtime._control = transport

        # Register an operation on the worker that mimics proxy_chat.
        @runtime.operation("proxy_chat")
        def _proxy_chat(payload, ctx):
            messages = (payload or {}).get("messages") or []
            last = messages[-1]["content"] if messages else ""
            return {
                "choices": [
                    {"message": {"role": "assistant", "content": f"worker-saw:{last}", "via_relay": ctx.via_relay}}
                ]
            }

        runtime._send_register()

        # Submit a relay request from the "caller" side.
        router = toolbox_app.app.extensions["relay_router"]
        chat_body = _json.dumps(
            {"model": "qwen4-35b-a3b", "messages": [{"role": "user", "content": "hello"}]}
        ).encode("utf-8")
        req = router.submit(
            "relay-sdk-01",
            "proxy_chat",
            chat_body,
            timeout_sec=10.0,
            caller_worker_id="chat-tool",
            caller_service_type="chat",
        )

        # One synchronous relay cycle (poll + execute + postback).
        results = runtime.poll_relay_once(wait_sec=1)
        self.assertEqual(len(results), 1)

        resp = req.future.result(timeout=5.0)
        self.assertEqual(resp.status_code, 200)
        payload = _json.loads(resp.body)
        self.assertEqual(payload["choices"][0]["message"]["content"], "worker-saw:hello")
        self.assertTrue(payload["choices"][0]["message"]["via_relay"])

    def test_relay_client_helper(self) -> None:
        """The in-process relay shim (used by chat/quiz services) must surface a
        clean relay timeout when no worker is polling."""
        self._register_worker(with_endpoints=True)
        with self.assertRaises(Exception) as ctx:
            self._shim.relay_chat(
                "llm-worker",
                {"model": "qwen4-35b-a3b", "messages": [{"role": "user", "content": "hi"}]},
                timeout=2,
            )
        self.assertIn("504", str(ctx.exception))

    def test_chat_tool_end_to_end_with_relay_worker(self) -> None:
        import base64
        import json as _json

        reg = self._register_worker(with_endpoints=True)
        self._login()

        models = self.client.get("/api/chat/models", base_url=BASE)
        self.assertEqual(models.status_code, 200)
        self.assertEqual(models.get_json()["models"][0]["name"], "qwen4-35b-a3b")

        created = self.client.post(
            "/api/chat/sessions",
            json={"model": "qwen4-35b-a3b"},
            headers={"X-CSRF-Token": self._csrf_token()},
            base_url=BASE,
        )
        self.assertEqual(created.status_code, 201)
        session_id = created.get_json()["session"]["id"]

        # Worker side: poll once after the user message is posted.
        worker_headers = {
            "X-API-Key": self.api_key,
            "X-Worker-Id": "relay-llm-01",
            "X-Worker-Lease": reg["worker_lease_token"],
        }

        sent_box: dict = {}

        def _send() -> None:
            resp = self.client.post(
                f"/api/chat/sessions/{session_id}/messages",
                json={"content": "What is 2+2?"},
                headers={"X-CSRF-Token": self._csrf_token()},
                base_url=BASE,
            )
            sent_box["status"] = resp.status_code
            sent_box["json"] = resp.get_json()

        def _worker() -> None:
            deadline = time.time() + 20.0
            while time.time() < deadline:
                poll = self.client.get(
                    "/api/services/relay/poll?wait_sec=1", headers=worker_headers, base_url=BASE
                )
                batch = poll.get_json().get("requests") or []
                if not batch:
                    continue
                results = []
                for req in batch:
                    payload = _json.loads(base64.b64decode(req["body_b64"]))
                    answer = {
                        "choices": [
                            {"message": {"role": "assistant", "content": "4"}}
                        ]
                    }
                    results.append(
                        {
                            "request_id": req["request_id"],
                            "status_code": 200,
                            "content_type": "application/json",
                            "headers": {},
                            "body_b64": base64.b64encode(_json.dumps(answer).encode()).decode(),
                        }
                    )
                self.client.post(
                    "/api/services/relay/result",
                    json={"results": results},
                    headers=worker_headers,
                    base_url=BASE,
                )
                return

        sender = threading.Thread(target=_send, daemon=True)
        sender.start()
        _worker()
        sender.join(timeout=15)
        self.assertFalse(sender.is_alive())

        self.assertEqual(sent_box.get("status"), 201)
        self.assertEqual(sent_box["json"]["message"]["content"], "4")

        detail = self.client.get(f"/api/chat/sessions/{session_id}", base_url=BASE)
        self.assertEqual(detail.status_code, 200)
        messages = detail.get_json()["messages"]
        roles = [m["role"] for m in messages]
        self.assertEqual(roles, ["user", "assistant"])


if __name__ == "__main__":
    unittest.main(verbosity=2)