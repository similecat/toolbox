"""Unit tests for the LLM Inference service category and its worker client."""
from __future__ import annotations

import json
import os
import shutil
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any, Dict

_TEST_DIR = tempfile.mkdtemp(prefix="toolbox_llm_test_")
os.environ.setdefault("TOOLBOX_DB_PATH", os.path.join(_TEST_DIR, "init_toolbox.db"))

import db as job_db  # noqa: E402
import app as toolbox_app  # noqa: E402

_CLIENTS_DIR = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", "clients"))
if _CLIENTS_DIR not in __import__("sys").path:
    __import__("sys").path.insert(0, _CLIENTS_DIR)

import llm_worker as llm_mod  # noqa: E402
from service_discovery.store import (  # noqa: E402
    ServiceValidationError,
    KNOWN_SERVICE_CATALOG,
    model_slug,
    normalize_llm_models,
)


def tearDownModule():
    job_db.close_conn()
    shutil.rmtree(_TEST_DIR, ignore_errors=True)


class FakeClock:
    def __init__(self, initial: float = 1_796_000_000.0) -> None:
        self.now = initial

    def __call__(self) -> float:
        return self.now


class LLMInferenceCategoryUnitTest(unittest.TestCase):
    def setUp(self) -> None:
        job_db.close_conn()
        self.db_file = os.path.join(_TEST_DIR, f"db_{self._testMethodName}.sqlite")
        job_db.DB_PATH = self.db_file
        job_db.init_db()

        self.clock = FakeClock()
        self.store = toolbox_app.app.extensions["service_store"]
        self._orig_clock = self.store._clock
        self.store._clock = self.clock

        toolbox_app.app.config["TESTING"] = True
        toolbox_app.app.secret_key = job_db.get_setting("secret_key")
        self.client = toolbox_app.app.test_client()
        self.api_headers = {"X-API-Key": job_db.get_api_key()}

    def tearDown(self) -> None:
        self.store._clock = self._orig_clock
        job_db.close_conn()

    def _register_llm(self, worker_id: str = "llm-worker-qwen4-35b-a3b-host-1", models=None):
        payload = {
            "worker_id": worker_id,
            "worker_name": "Qwen4 LLM Node",
            "service_type": "llm-worker",
            "service_version": "1.1.0",
            "host_name": "gpu-box-01",
            "os_info": "Windows 11 x86_64",
            "endpoints": [{"protocol": "http", "host": "10.0.0.99", "port": 9600}],
            "capabilities": {
                "models": models
                or [{"name": "Qwen4-35B-A3B", "slug": "qwen4-35b-a3b", "api_style": "openai"}],
                "operations": ["list_models", "proxy_chat", "proxy_raw"],
            },
            "max_concurrency": 8,
        }
        return self.client.post(
            "/api/services/register", json=payload, headers=self.api_headers
        )

    def _register_inference(self, worker_id: str = "llm-inference-qwen4-35b-a3b-host-1", **overrides):
        payload = {
            "worker_id": worker_id,
            "worker_name": "Basalt Qwen4 Direct",
            "service_type": "llm-inference",
            "service_version": "1.1.0",
            "host_name": "gpu-box-01",
            "os_info": "Ubuntu 24.04.2 LTS (x86_64)",
            "endpoints": [
                {"protocol": "http", "host": "127.0.0.1", "port": 8080, "scope": "loopback", "api_prefix": "/v1"},
                {"protocol": "http", "host": "192.168.0.132", "port": 8080, "scope": "lan_ipv4", "api_prefix": "/v1"},
                {"protocol": "http", "host": "240e:b8f:6c7e:b300:fdcf:ccdd:3fa2:252d", "port": 8080, "scope": "ipv6", "api_prefix": "/v1"},
                {"protocol": "http", "host": "114.86.33.207", "port": 8080, "scope": "public", "api_prefix": "/v1"},
            ],
            "capabilities": {
                "models": [{"name": "Qwen4-35B-A3B", "slug": "qwen4-35b-a3b"}],
                "backend": "http://127.0.0.1:8080",
                "backend_health": {"status": "ok", "model": "Qwen4-35B-A3B", "max_context": 1048576},
                "backend_api_key": "basalt-secret-key-123",
            },
            "max_concurrency": 16,
        }
        payload.update(overrides)
        return self.client.post(
            "/api/services/register", json=payload, headers=self.api_headers
        )

    # ------------------------------------------------------------
    # Catalog & validation
    # ------------------------------------------------------------

    def test_service_type_catalog_enforced(self) -> None:
        self.assertIn("llm-worker", KNOWN_SERVICE_CATALOG)
        self.assertTrue(KNOWN_SERVICE_CATALOG["llm-worker"]["model_discriminated"])
        self.assertIn("llm-inference", KNOWN_SERVICE_CATALOG)
        self.assertTrue(KNOWN_SERVICE_CATALOG["llm-inference"]["direct_backend"])
        # Free-form legacy categories still register (backward compatible)
        resp = self.client.post(
            "/api/services/register",
            json={"worker_id": "ocr-01", "worker_name": "ocr", "service_type": "ocr"},
            headers=self.api_headers,
        )
        self.assertEqual(resp.status_code, 200)
        # But invalid shapes are still rejected
        bad = self.client.post(
            "/api/services/register",
            json={"worker_id": "Bad Id!", "worker_name": "x", "service_type": "ocr"},
            headers=self.api_headers,
        )
        self.assertEqual(bad.status_code, 400)

    def test_llm_worker_requires_models(self) -> None:
        resp = self.client.post(
            "/api/services/register",
            json={
                "worker_id": "llm-nomodel",
                "worker_name": "no models",
                "service_type": "llm-worker",
                "capabilities": {"operations": ["list_models"]},
            },
            headers=self.api_headers,
        )
        self.assertEqual(resp.status_code, 400)
        self.assertIn("capabilities.models", resp.get_json()["error"])

        # Empty list also rejected; malformed entries rejected too
        for bad in ([], [{"nope": 1}], "not-a-list"):
            resp = self.client.post(
                "/api/services/register",
                json={
                    "worker_id": "llm-bad",
                    "worker_name": "bad",
                    "service_type": "llm-worker",
                    "capabilities": {"models": bad},
                },
                headers=self.api_headers,
            )
            self.assertEqual(resp.status_code, 400)

    def test_llm_inference_requires_backend(self) -> None:
        resp = self.client.post(
            "/api/services/register",
            json={
                "worker_id": "llm-inf-nobackend",
                "worker_name": "no backend",
                "service_type": "llm-inference",
                "capabilities": {"models": [{"name": "X"}]},
            },
            headers=self.api_headers,
        )
        self.assertEqual(resp.status_code, 400)
        self.assertIn("capabilities.backend", resp.get_json()["error"])

    def test_normalize_llm_models_and_slug(self) -> None:
        self.assertEqual(model_slug("Qwen4-35B-A3B"), "qwen4-35b-a3b")
        normalized = normalize_llm_models(
            [
                {
                    "name": "Qwen4-35B-A3B",
                    "size": "35B",
                    "quantization": "FP8",
                    "context_length": 262144,
                    "api_style": "openai",
                    "vram_gb": 48.5,
                },
                {"name": "Qwen4-35B-A3B"},  # duplicate slug skipped
            ]
        )
        self.assertEqual(len(normalized), 1)
        entry = normalized[0]
        self.assertEqual(entry["slug"], "qwen4-35b-a3b")
        self.assertEqual(entry["context_length"], 262144)
        self.assertEqual(entry["vram_gb"], 48.5)

    def test_heartbeat_capabilities_revalidated(self) -> None:
        resp = self._register_llm()
        self.assertEqual(resp.status_code, 200)
        # Heartbeat clearing models on an llm-worker is rejected
        hb = self.client.post(
            "/api/services/heartbeat",
            json={"worker_id": "llm-worker-qwen4-35b-a3b-host-1", "capabilities": {"models": []}},
            headers=self.api_headers,
        )
        self.assertEqual(hb.status_code, 400)
        # Normal heartbeat without capabilities succeeds
        hb2 = self.client.post(
            "/api/services/heartbeat",
            json={"worker_id": "llm-worker-qwen4-35b-a3b-host-1"},
            headers=self.api_headers,
        )
        self.assertEqual(hb2.status_code, 204)

    # ------------------------------------------------------------
    # Model-discriminated listing & discovery
    # ------------------------------------------------------------

    def test_model_filter_and_discovery(self) -> None:
        self.assertEqual(self._register_llm().status_code, 200)
        # Second llm-worker serving a different model on the same category
        resp2 = self.client.post(
            "/api/services/register",
            json={
                "worker_id": "llm-worker-llama3-70b-host-2",
                "worker_name": "Llama Node",
                "service_type": "llm-worker",
                "endpoints": [{"protocol": "http", "host": "192.168.0.200", "port": 9600}],
                "capabilities": {"models": [{"name": "Llama-3.3-70B", "slug": "llama-3-3-70b"}]},
            },
            headers=self.api_headers,
        )
        self.assertEqual(resp2.status_code, 200)

        listing = self.client.get("/api/services?service_type=llm-worker", headers=self.api_headers).get_json()
        self.assertEqual(len(listing["workers"]), 2)
        cat = listing["service_catalog"][0]
        self.assertEqual(cat["display_name"], "LLM Worker (P2P)")
        self.assertTrue(cat["model_discriminated"])
        self.assertEqual(cat["models"], ["Llama-3.3-70B", "Qwen4-35B-A3B"])

        filtered = self.client.get("/api/services?model=qwen4-35b-a3b", headers=self.api_headers).get_json()
        self.assertEqual([w["worker_id"] for w in filtered["workers"]], ["llm-worker-qwen4-35b-a3b-host-1"])

        by_name = self.client.get("/api/services?model=Qwen4-35B-A3B", headers=self.api_headers).get_json()
        self.assertEqual(len(by_name["workers"]), 1)

        disc = self.client.get(
            "/api/services/discover/llm-worker?capability=model:qwen4-35b-a3b",
            headers=self.api_headers,
        ).get_json()
        self.assertEqual([p["worker_id"] for p in disc["peers"]], ["llm-worker-qwen4-35b-a3b-host-1"])

        disc_model = self.client.get(
            "/api/services/discover/llm-worker?model=llama-3-3-70b",
            headers=self.api_headers,
        ).get_json()
        self.assertEqual([p["worker_id"] for p in disc_model["peers"]], ["llm-worker-llama3-70b-host-2"])

        # Unregistered / unknown categories simply yield no peers (free-form legacy types allowed)
        bad = self.client.get("/api/services/discover/ocr", headers=self.api_headers)
        self.assertEqual(bad.status_code, 200)
        self.assertEqual(bad.get_json()["peers"], [])

    def test_backend_api_key_visibility(self) -> None:
        self.assertEqual(self._register_inference().status_code, 200)

        # API-key clients see the backend key (top-level convenience field + capabilities)
        listing = self.client.get("/api/services?service_type=llm-inference", headers=self.api_headers).get_json()
        w = listing["workers"][0]
        self.assertEqual(w["backend_api_key"], "basalt-secret-key-123")
        self.assertEqual(w["capabilities"]["backend_api_key"], "basalt-secret-key-123")

        # Discovery also exposes it to API-key clients
        disc = self.client.get("/api/services/discover/llm-inference", headers=self.api_headers).get_json()
        self.assertEqual(disc["peers"][0]["backend_api_key"], "basalt-secret-key-123")

        # Worker detail exposes it too
        detail = self.client.get("/api/services/llm-inference-qwen4-35b-a3b-host-1", headers=self.api_headers).get_json()
        self.assertEqual(detail["worker"]["backend_api_key"], "basalt-secret-key-123")

        # Unauthenticated (no session, no API key) -> 401 at the app gate
        anon = self.client.get("/api/services?service_type=llm-inference")
        self.assertEqual(anon.status_code, 401)

        # Logged-in web session users see the key as well (policy: all logged-in users)
        import hashlib as _hl
        user = job_db.get_user_by_email("viewer@toolbox.local") or job_db.create_user(
            "viewer@toolbox.local", _hl.sha256(b"pw").hexdigest(), is_admin=False
        )
        with self.client.session_transaction() as sess:
            sess["user_id"] = user["id"]
            sess["pwd_updated_at"] = user["updated_at"]
        listing2 = self.client.get("/api/services?service_type=llm-inference").get_json()
        self.assertEqual(listing2["workers"][0]["backend_api_key"], "basalt-secret-key-123")

        # llm-worker views never carry backend keys even for trusted clients
        self._register_llm()
        listing3 = self.client.get("/api/services?service_type=llm-worker", headers=self.api_headers).get_json()
        self.assertNotIn("backend_api_key", listing3["workers"][0])

    def test_inference_endpoints_multi_scope(self) -> None:
        self.assertEqual(self._register_inference().status_code, 200)
        w = self.client.get("/api/services/llm-inference-qwen4-35b-a3b-host-1", headers=self.api_headers).get_json()["worker"]
        scopes = {ep["scope"] for ep in w["endpoints"]}
        self.assertEqual(scopes, {"loopback", "lan_ipv4", "ipv6", "public"})
        ipv6_ep = [ep for ep in w["endpoints"] if ep["scope"] == "ipv6"][0]
        self.assertTrue(ipv6_ep["url"].startswith("http://[240e:"))
        health = w["capabilities"]["backend_health"]
        self.assertEqual(health["status"], "ok")
        self.assertEqual(health["max_context"], 1048576)

    def test_worker_sdk_download_route_for_llm_worker(self) -> None:
        resp = self.client.get("/api/services/llm_worker.py", headers=self.api_headers)
        self.assertEqual(resp.status_code, 200)
        self.assertIn(b"create_llm_worker_runtime", resp.data)
        # Legacy alias still serves the same script
        resp_legacy = self.client.get("/api/services/llm_inference_worker.py", headers=self.api_headers)
        self.assertEqual(resp_legacy.status_code, 200)


class _WSGIAdapter(BaseHTTPRequestHandler):
    """Minimal WSGI bridge so worker_sdk can register against the live Flask app."""

    protocol_version = "HTTP/1.0"

    def _run(self) -> None:
        length = int(self.headers.get("Content-Length") or "0")
        body = self.rfile.read(length) if length > 0 else b""
        environ = {
            "REQUEST_METHOD": self.command,
            "PATH_INFO": self.path.split("?", 1)[0],
            "QUERY_STRING": self.path.split("?", 1)[1] if "?" in self.path else "",
            "SERVER_NAME": "127.0.0.1",
            "SERVER_PORT": str(self.server.server_port),
            "SERVER_PROTOCOL": "HTTP/1.1",
            "wsgi.input": __import__("io").BytesIO(body),
            "wsgi.errors": __import__("sys").stderr,
            "wsgi.url_scheme": "http",
            "CONTENT_TYPE": self.headers.get("Content-Type") or "",
            "CONTENT_LENGTH": str(length),
        }
        for hk, hv in self.headers.items():
            key = "HTTP_" + hk.upper().replace("-", "_")
            environ[key] = hv
        status_holder = {}
        header_holder = {}

        def start_response(status, headers):
            status_holder["status"] = int(status.split(" ", 1)[0])
            header_holder["headers"] = headers

        chunks = []
        try:
            for chunk in toolbox_app.app(environ, start_response):
                chunks.append(chunk)
        except Exception:
            self.send_response(500)
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        raw = b"".join(chunks)
        self.send_response(status_holder.get("status", 200))
        sent_len = False
        for hk, hv in header_holder.get("headers", []):
            if hk.lower() == "content-length":
                sent_len = True
            self.send_header(hk, hv)
        if not sent_len:
            self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        if raw:
            self.wfile.write(raw)

    do_GET = do_POST = do_DELETE = do_PUT = _run

    def log_message(self, *_args: Any) -> None:
        return


class LLMWorkerProbeAndProxyUnitTest(unittest.TestCase):
    """Mock OpenAI-compatible backend + full P2P round-trip against llm-inference peer."""

    def setUp(self) -> None:
        self.backend_requests: list = []

        outer = self

        class _MockBackend(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def do_GET(self) -> None:  # noqa: N802
                outer.backend_requests.append(("GET", self.path))
                if self.path == "/v1/models":
                    body = json.dumps(
                        {
                            "object": "list",
                            "data": [
                                {"id": "Qwen4-35B-A3B", "object": "model", "owned_by": "basalt"},
                                {"id": "Qwen4-35B-A3B", "object": "model", "owned_by": "basalt"},
                            ],
                        }
                    ).encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                    return
                self.send_response(404)
                self.send_header("Content-Length", "0")
                self.end_headers()

            def do_POST(self) -> None:  # noqa: N802
                length = int(self.headers.get("Content-Length") or "0")
                raw = self.rfile.read(length)
                outer.backend_requests.append(("POST", self.path, raw))
                body = json.dumps(
                    {
                        "id": "chatcmpl-1",
                        "object": "chat.completion",
                        "model": "Qwen4-35B-A3B",
                        "choices": [{"index": 0, "message": {"role": "assistant", "content": "pong"}}],
                        "echo": json.loads(raw.decode("utf-8")) if raw else None,
                    }
                ).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *_args: Any) -> None:
                return

        self.backend = ThreadingHTTPServer(("127.0.0.1", 0), _MockBackend)
        self.backend_thread = threading.Thread(target=self.backend.serve_forever, daemon=True)
        self.backend_thread.start()
        self.backend_url = f"http://127.0.0.1:{self.backend.server_port}"

        # Stand up the Toolbox server (HTTP) so worker registration succeeds
        self.server = ThreadingHTTPServer(("127.0.0.1", 0), _WSGIAdapter)
        self.server_thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.server_thread.start()
        self.server_url = f"http://127.0.0.1:{self.server.server_port}"

    def tearDown(self) -> None:
        self.backend.shutdown()
        self.backend.server_close()
        self.server.shutdown()
        self.server.server_close()

    def test_probe_local_models(self) -> None:
        models = llm_mod.probe_local_models(self.backend_url)
        self.assertEqual(len(models), 1)  # duplicate slugs deduplicated
        self.assertEqual(models[0]["name"], "Qwen4-35B-A3B")
        self.assertEqual(models[0]["slug"], "qwen4-35b-a3b")

    def test_worker_id_and_registration_payload(self) -> None:
        models = llm_mod.probe_local_models(self.backend_url)
        runtime = llm_mod.create_llm_worker_runtime(
            server_url=self.server_url,
            api_key=job_db.get_api_key(),
            models=models,
            enable_p2p_server=False,
            quiet=True,
        )
        runtime.start()
        try:
            self.assertTrue(runtime.worker_id.startswith("llm-worker-qwen4-35b-a3b-"))
            self.assertEqual(runtime.service_type, "llm-worker")
            self.assertEqual(runtime.capabilities["models"][0]["slug"], "qwen4-35b-a3b")
            self.assertIn("list_models", runtime.capabilities["operations"])
        finally:
            runtime.stop()

    def test_inference_runtime_dual_registration(self) -> None:
        models = llm_mod.probe_local_models(self.backend_url)
        worker_rt = llm_mod.create_llm_worker_runtime(
            server_url=self.server_url,
            api_key=job_db.get_api_key(),
            models=models,
            enable_p2p_server=False,
            quiet=True,
        )
        inference_rt = llm_mod.create_llm_inference_runtime(
            server_url=self.server_url,
            api_key=job_db.get_api_key(),
            models=models,
            inference_url=self.backend_url,
            inference_api_key="basalt-test-key",
            extra_endpoints=[
                {"protocol": "http", "host": "127.0.0.1", "port": 8080, "scope": "loopback", "api_prefix": "/v1"},
                {"protocol": "http", "host": "192.168.0.132", "port": 8080, "scope": "lan_ipv4", "api_prefix": "/v1"},
            ],
            quiet=True,
        )
        worker_rt.start()
        inference_rt.start()
        try:
            self.assertEqual(inference_rt.service_type, "llm-inference")
            self.assertTrue(inference_rt.worker_id.startswith("llm-inference-qwen4-35b-a3b-"))
            self.assertEqual(inference_rt.capabilities["backend_api_key"], "basalt-test-key")
            self.assertEqual(inference_rt.capabilities["backend"], self.backend_url)
            self.assertTrue(inference_rt.enable_p2p_server is False)
            # Both registered on the live server under their own service types
            listing = toolbox_app.app.test_client()
            listing.get  # noqa: B018  (test client not needed; store check below)
            store = toolbox_app.app.extensions["service_store"]
            now = store._clock()
            ids = {rec["worker_id"]: rec["service_type"] for rec in store._get_cache()[1].values()}
            self.assertIn(worker_rt.worker_id, ids)
            self.assertEqual(ids[worker_rt.worker_id], "llm-worker")
            self.assertIn(inference_rt.worker_id, ids)
            self.assertEqual(ids[inference_rt.worker_id], "llm-inference")
        finally:
            worker_rt.stop()
            inference_rt.stop()

    def test_build_backend_endpoints_scopes(self) -> None:
        eps = llm_mod.build_backend_endpoints(
            "http://127.0.0.1:8080",
            include_public=False,
        )
        scopes = {ep["scope"] for ep in eps}
        self.assertIn("loopback", scopes)
        self.assertTrue(all(ep["api_prefix"] == "/v1" for ep in eps))
        # Non-loopback host keeps its own address as lan_ipv4
        eps2 = llm_mod.build_backend_endpoints(
            "http://10.1.2.3:9000",
            include_public=False,
        )
        self.assertIn("lan_ipv4", {ep["scope"] for ep in eps2})

    def test_p2p_list_models_and_proxy_chat_roundtrip(self) -> None:
        models = llm_mod.probe_local_models(self.backend_url)
        runtime = llm_mod.create_llm_worker_runtime(
            server_url=self.server_url,
            api_key=job_db.get_api_key(),
            models=models,
            inference_url=self.backend_url,
            listen_port=0,  # ephemeral port for tests
            quiet=True,
        )
        with runtime:
            from worker_sdk import PeerCallContext

            list_models = runtime._operations["list_models"]
            result = list_models(
                {},
                PeerCallContext(
                    operation="list_models",
                    caller_worker_id="x",
                    caller_service_type="tts",
                    headers={},
                    query_params={},
                ),
            )
            self.assertEqual(result["models"][0]["name"], "Qwen4-35B-A3B")

            proxy_chat = runtime._operations["proxy_chat"]
            ctx = PeerCallContext(
                operation="proxy_chat",
                caller_worker_id="x",
                caller_service_type="tts",
                headers={},
                query_params={},
                raw_body=json.dumps({"model": "Qwen4-35B-A3B", "messages": [{"role": "user", "content": "ping"}]}).encode("utf-8"),
            )
            resp = proxy_chat({}, ctx)
            if resp.status_code != 200:
                print("BACKEND_REQS:", self.backend_requests)
                print("PROXY_ERR:", resp.status_code, resp.data[:400])
            self.assertEqual(resp.status_code, 200)
            decoded = json.loads(resp.data.decode("utf-8"))
            self.assertEqual(decoded["model"], "Qwen4-35B-A3B")
            self.assertEqual(decoded["choices"][0]["message"]["content"], "pong")
            # Backend received the passthrough body verbatim on /v1/chat/completions
            self.assertEqual(self.backend_requests[1][:2], ("POST", "/v1/chat/completions"))

            proxy_raw = runtime._operations["proxy_raw"]
            resp2 = proxy_raw(
                {"path": "/v1/models"},
                PeerCallContext(
                    operation="proxy_raw",
                    caller_worker_id="x",
                    caller_service_type="tts",
                    headers={},
                    query_params={},
                ),
            )
            self.assertEqual(resp2.status_code, 200)
            self.assertIn(b"Qwen4-35B-A3B", resp2.data)

    def test_proxy_chat_backend_unreachable_returns_503(self) -> None:
        runtime = llm_mod.create_llm_worker_runtime(
            server_url=self.server_url,
            api_key=job_db.get_api_key(),
            models=[{"name": "Ghost", "slug": "ghost"}],
            inference_url="http://127.0.0.1:1",  # closed port
            listen_port=0,
            quiet=True,
        )
        with runtime:
            from worker_sdk import PeerCallContext

            proxy_chat = runtime._operations["proxy_chat"]
            ctx = PeerCallContext(
                operation="proxy_chat",
                caller_worker_id="x",
                caller_service_type="tts",
                headers={},
                query_params={},
                raw_body=b'{"messages": []}',
            )
            resp = proxy_chat({}, ctx)
            self.assertEqual(resp.status_code, 503)
            self.assertIn("unreachable", resp.data.decode("utf-8"))


if __name__ == "__main__":
    unittest.main(verbosity=2)