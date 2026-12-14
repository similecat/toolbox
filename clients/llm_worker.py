#!/usr/bin/env python3
"""LLM Worker for Web Toolbox (Service Discovery + P2P Mesh Enabled).

A single process registers TWO worker services on the Toolbox fleet:

  1. service_type="llm-worker" — the Toolbox P2P worker bridging a locally
     running OpenAI-compatible inference server (e.g. Basalt serving
     Qwen4-35B-A3B):
       - P2P operations (POST /peer/v1/invoke/<op>):
           list_models : models currently served by this worker
           proxy_chat  : raw OpenAI /v1/chat/completions passthrough
           proxy_raw   : arbitrary path passthrough, e.g. {"path": "/v1/models"}
       - capabilities.models[] is probed live from {inference_url}/v1/models
         at startup and every --model-refresh-sec seconds.

  2. service_type="llm-inference" — direct registration of the underlying
     inference backend (Basalt) itself:
       - exposes the backend's OWN port (no P2P server); endpoints are
         advertised with loopback / lan_ipv4 / ipv6 / public scopes so peers
         can reach Basalt directly;
       - capabilities carry backend metadata, live /health status
         (status, model, max_context, loaded, ...) refreshed on each heartbeat
         cycle, and the backend API key (capabilities.backend_api_key).
       - The central server returns backend_api_key to every authenticated
         Toolbox client (web session or shared API key).

Discovery examples on the central server:
  GET /api/services?service_type=llm-worker
  GET /api/services?service_type=llm-inference&model=Qwen4-35B-A3B
  GET /api/services/discover/llm-worker?capability=model:qwen4-35b-a3b

Zero third-party dependencies (Python 3.8+ standard library only).

Examples:
  # Run interactively:
  python llm_worker.py --server https://byang.japaneast.cloudapp.azure.com \
      --api-key <KEY> --inference-url http://127.0.0.1:8080 \
      --inference-api-key <BASALT_KEY>

  # Install & start as boot-time auto-start service (Linux systemd /
  # Windows Scheduled Task /SC ONSTART):
  sudo python llm_worker.py --server ... --api-key <KEY> --install-service
"""
from __future__ import annotations

import argparse
import ipaddress
import json
import os
import re
import shutil
import signal
import socket
import ssl
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from pathlib import Path
from typing import Any, Dict, List, Optional

_THIS_DIR = Path(__file__).resolve().parent
if str(_THIS_DIR) not in sys.path:
    sys.path.insert(0, str(_THIS_DIR))

from worker_sdk import (  # noqa: E402
    PeerBinaryResponse,
    PeerCallContext,
    ToolboxWorkerRuntime,
    discover_primary_ipv4,
    discover_primary_ipv6,
    discover_public_ip,
)

DEFAULT_SERVER_URL = "https://byang.japaneast.cloudapp.azure.com"
DEFAULT_INFERENCE_URL = "http://127.0.0.1:8080"
LLM_WORKER_SERVICE_TYPE = "llm-worker"
LLM_INFERENCE_SERVICE_TYPE = "llm-inference"
DEFAULT_LISTEN_PORT = 9600
DEFAULT_PROXY_TIMEOUT_SEC = 300.0
DEFAULT_MODEL_REFRESH_SEC = 300
DEFAULT_HEALTH_REFRESH_SEC = 30

WINDOWS_TASK_NAME = "ToolboxLLMWorker"
WINDOWS_WRAPPER_NAME = "toolbox_llm_worker.cmd"
LINUX_UNIT_NAME = "toolbox-llm-worker.service"
LINUX_UNIT_PATH = Path("/etc/systemd/system") / LINUX_UNIT_NAME


# ============================================================
# OpenAI-compatible model & health probing
# ============================================================

def _slugify(raw: Any) -> str:
    val = str(raw or "").strip().lower()
    slug = re.sub(r"[^a-z0-9]+", "-", val).strip("-")
    return slug[:64] or "unknown-model"


def _http_json(url: str, *, timeout: float, verify_ssl: bool, api_key: Optional[str]):
    headers = {"Accept": "application/json", "User-Agent": "ToolboxLLMWorker/1.1"}
    if api_key:
        headers["Authorization"] = f"Bearer {api_key.strip()}"
    req = urllib.request.Request(url, headers=headers)
    ctx = None
    if url.lower().startswith("https://"):
        ctx = ssl.create_default_context() if verify_ssl else ssl._create_unverified_context()
    with urllib.request.urlopen(req, timeout=timeout, context=ctx) as resp:
        return json.loads(resp.read().decode("utf-8", errors="replace"))


def probe_local_models(
    inference_url: str,
    *,
    timeout: float = 8.0,
    verify_ssl: bool = False,
    api_key: Optional[str] = None,
) -> List[Dict[str, Any]]:
    """GET {inference_url}/v1/models and normalize entries into capabilities.models items."""
    base = inference_url.rstrip("/")
    body = _http_json(f"{base}/v1/models", timeout=timeout, verify_ssl=verify_ssl, api_key=api_key)

    models: List[Dict[str, Any]] = []
    seen = set()
    for item in (body.get("data") or []):
        if not isinstance(item, dict):
            continue
        name = str(item.get("id") or item.get("name") or "").strip()
        if not name:
            continue
        slug = _slugify(name)
        if slug in seen:
            continue
        seen.add(slug)
        entry: Dict[str, Any] = {"name": name, "slug": slug}
        owned_by = str(item.get("owned_by") or "").strip()
        if owned_by:
            entry["api_style"] = "openai"
            entry["size"] = owned_by[:64]
        models.append(entry)
    return models


def probe_backend_health(
    inference_url: str,
    *,
    timeout: float = 5.0,
    verify_ssl: bool = False,
    api_key: Optional[str] = None,
) -> Dict[str, Any]:
    """GET {inference_url}/health (Basalt) — best-effort live backend status summary."""
    base = inference_url.rstrip("/")
    try:
        body = _http_json(f"{base}/health", timeout=timeout, verify_ssl=verify_ssl, api_key=api_key)
    except Exception:
        return {"status": "unreachable"}
    if not isinstance(body, dict):
        return {"status": "unknown"}
    health: Dict[str, Any] = {"status": str(body.get("status") or "unknown")[:32]}
    for field in ("model", "version"):
        val = str(body.get(field) or "").strip()
        if val:
            health[field] = val[:128]
    for field in ("max_context", "loaded", "images"):
        if field in body:
            health[field] = body[field]
    return health


# ============================================================
# Worker factories
# ============================================================

def _host_label() -> str:
    label = re.sub(r"[^A-Za-z0-9._-]+", "-", socket.gethostname() or "host").strip("-")[:32]
    return label or "host"


def create_llm_worker_runtime(
    *,
    server_url: str,
    api_key: str,
    models: List[Dict[str, Any]],
    worker_name: Optional[str] = None,
    listen_host: str = "0.0.0.0",
    listen_port: int = DEFAULT_LISTEN_PORT,
    inference_url: str = DEFAULT_INFERENCE_URL,
    max_concurrency: int = 8,
    heartbeat_interval: int = 30,
    inference_api_key: Optional[str] = None,
    verify_ssl: bool = False,
    ca_cert: Optional[str] = None,
    enable_p2p_server: bool = True,
    enable_relay: bool = True,
    quiet: bool = False,
) -> ToolboxWorkerRuntime:
    """Build the P2P 'llm-worker' runtime proxying `inference_url` for `models`."""
    if not models:
        raise ValueError("at least one model entry is required for an llm-worker")

    main_slug = _slugify(models[0].get("name"))
    worker_id = f"llm-worker-{main_slug}-{_host_label()}-{os.getpid()}"[:128]

    capabilities: Dict[str, Any] = {
        "models": models,
        "api_styles": ["openai"],
        "model_slugs": [str(m.get("slug") or _slugify(m.get("name"))) for m in models],
        "backend": inference_url,
        "proxy_timeout_sec": DEFAULT_PROXY_TIMEOUT_SEC,
        "transport": ["p2p", "relay"] if enable_relay else ["p2p"],
    }

    runtime = ToolboxWorkerRuntime(
        server_url=server_url,
        api_key=api_key,
        service_type=LLM_WORKER_SERVICE_TYPE,
        worker_name=worker_name or f"{main_slug} LLM Worker",
        worker_id=worker_id,
        service_version="1.1.0",
        capabilities=capabilities,
        max_concurrency=max_concurrency,
        heartbeat_interval=heartbeat_interval,
        listen_host=listen_host,
        listen_port=listen_port,
        enable_p2p_server=enable_p2p_server,
        enable_relay=enable_relay,
        verify_ssl=verify_ssl,
        ca_cert=ca_cert,
        quiet=quiet,
    )

    # ------------------------------------------------------------
    # P2P operations
    # ------------------------------------------------------------

    @runtime.operation("list_models")
    def op_list_models(payload: Dict[str, Any], ctx: PeerCallContext) -> Dict[str, Any]:
        return {"models": list(capabilities.get("models") or [])}

    def _proxy_openai(
        method: str,
        path: str,
        body: Optional[bytes],
        content_type: str,
        timeout: float,
    ) -> PeerBinaryResponse:
        base = inference_url.rstrip("/")
        full = f"{base}{path}"
        req = urllib.request.Request(full, data=body, method=method)
        req.add_header("Content-Type", content_type or "application/json")
        req.add_header("Accept", "application/json")
        req.add_header("User-Agent", "ToolboxLLMWorker/1.1")
        if inference_api_key:
            req.add_header("Authorization", f"Bearer {inference_api_key.strip()}")
        proxy_ctx = None
        if full.lower().startswith("https://"):
            proxy_ctx = ssl.create_default_context() if verify_ssl else ssl._create_unverified_context()
        try:
            with urllib.request.urlopen(req, timeout=timeout, context=proxy_ctx) as resp:
                data = resp.read()
                headers = {k.lower(): v for k, v in resp.headers.items()}
                status = getattr(resp, "status", 200)
                return PeerBinaryResponse(
                    data=data,
                    content_type=headers.get("content-type", "application/json"),
                    status_code=status,
                    headers=headers,
                )
        except urllib.error.HTTPError as http_err:
            err_body = http_err.read()
            return PeerBinaryResponse(
                data=err_body,
                content_type=(http_err.headers.get("Content-Type") or "application/json"),
                status_code=http_err.code,
            )
        except Exception as exc:
            return PeerBinaryResponse(
                data=json.dumps(
                    {"error": f"Local inference backend unreachable ({full}): {type(exc).__name__}: {exc}"}
                ).encode("utf-8"),
                content_type="application/json",
                status_code=503,
            )

    @runtime.operation("proxy_chat")
    def op_proxy_chat(payload: Dict[str, Any], ctx: PeerCallContext) -> PeerBinaryResponse:
        """Forward an OpenAI chat-completions request to the local inference backend.

        Payload may be either the full OpenAI body ({"model", "messages", ...})
        or {"body": {...}}. Raw non-JSON bodies are passed through verbatim.
        """
        raw = ctx.raw_body
        if not raw and payload:
            raw = json.dumps(payload.get("body", payload)).encode("utf-8")
        if not raw:
            raise ValueError("proxy_chat requires a non-empty chat completion body")
        timeout = float(payload.get("timeout") or DEFAULT_PROXY_TIMEOUT_SEC) if isinstance(payload, dict) else DEFAULT_PROXY_TIMEOUT_SEC
        ctype = ctx.headers.get("content-type", "application/json")
        return _proxy_openai("POST", "/v1/chat/completions", raw, ctype, timeout)

    @runtime.operation("proxy_raw")
    def op_proxy_raw(payload: Dict[str, Any], ctx: PeerCallContext) -> PeerBinaryResponse:
        """Path passthrough: {"path": "/v1/models", "timeout": 15} -> GET on backend."""
        path = str((payload or {}).get("path") or "").strip()
        if not path.startswith("/"):
            raise ValueError("proxy_raw requires payload.path starting with '/'")
        timeout = float(payload.get("timeout") or 30.0)
        return _proxy_openai("GET", path, None, "application/json", timeout)

    return runtime


def create_llm_inference_runtime(
    *,
    server_url: str,
    api_key: str,
    models: List[Dict[str, Any]],
    inference_url: str,
    inference_api_key: Optional[str] = None,
    worker_name: Optional[str] = None,
    heartbeat_interval: int = 30,
    extra_endpoints: Optional[List[Dict[str, Any]]] = None,
    verify_ssl: bool = False,
    ca_cert: Optional[str] = None,
    quiet: bool = False,
) -> ToolboxWorkerRuntime:
    """Build the direct 'llm-inference' registration for the Basalt backend itself.

    No P2P server: the worker advertises the backend's own port across
    loopback / lan_ipv4 / ipv6 / public scopes so callers hit Basalt directly.
    """
    if not models:
        raise ValueError("at least one model entry is required for an llm-inference registration")

    main_slug = _slugify(models[0].get("name"))
    worker_id = f"llm-inference-{main_slug}-{_host_label()}"[:128]

    capabilities: Dict[str, Any] = {
        "models": models,
        "api_styles": ["openai"],
        "model_slugs": [str(m.get("slug") or _slugify(m.get("name"))) for m in models],
        "backend": inference_url,
        "direct": True,
    }
    if inference_api_key:
        capabilities["backend_api_key"] = inference_api_key.strip()

    runtime = ToolboxWorkerRuntime(
        server_url=server_url,
        api_key=api_key,
        service_type=LLM_INFERENCE_SERVICE_TYPE,
        worker_name=worker_name or f"Basalt {main_slug} Inference",
        worker_id=worker_id,
        service_version="1.1.0",
        capabilities=capabilities,
        max_concurrency=16,
        heartbeat_interval=heartbeat_interval,
        enable_p2p_server=False,
        extra_endpoints=list(extra_endpoints or []),
        verify_ssl=verify_ssl,
        ca_cert=ca_cert,
        quiet=quiet,
    )
    return runtime


def build_backend_endpoints(
    inference_url: str,
    *,
    include_public: bool = True,
    public_probe_urls: Optional[List[str]] = None,
    timeout: float = 3.0,
) -> List[Dict[str, Any]]:
    """Advertise the inference backend port with loopback / lan_ipv4 / ipv6 / public scopes.

    Endpoints use api_prefix="/v1" so generic HTTP clients can reach the
    OpenAI-compatible routes ({base}/v1/models, /v1/chat/completions) directly.
    """
    parsed = urllib.request.urlsplit(inference_url if "//" in inference_url else f"http://{inference_url}")
    protocol = (parsed.scheme or "http").lower()
    host = (parsed.hostname or "").strip()
    try:
        port = int(parsed.port) if parsed.port else (443 if protocol == "https" else 80)
    except ValueError:
        port = 0
    if not host or not port:
        return []

    eps: List[Dict[str, Any]] = []
    try:
        ipaddress.ip_address(host)
        host_is_ip = True
    except ValueError:
        host_is_ip = False

    def _add(ep_host: str, scope: str) -> None:
        if not ep_host:
            return
        eps.append(
            {
                "protocol": protocol,
                "host": ep_host,
                "port": port,
                "scope": scope,
                "api_prefix": "/v1",
            }
        )

    if host_is_ip:
        if host in ("127.0.0.1", "::1", "localhost"):
            _add("127.0.0.1", "loopback")
        else:
            _add(host, "lan_ipv4")
        lan_v4 = discover_primary_ipv4()
        if lan_v4 and lan_v4 != host:
            _add(lan_v4, "lan_ipv4")
        lan_v6 = discover_primary_ipv6()
        if lan_v6 and lan_v6 != host:
            _add(lan_v6, "ipv6")
        if include_public:
            public_ip = discover_public_ip(timeout=timeout, probe_urls=public_probe_urls)
            if public_ip and public_ip != lan_v4 and public_ip != host:
                _add(public_ip, "public")
    else:
        _add(host, "hostname")
    return eps


# ============================================================
# Background service installer (boot-time auto-start)
# ============================================================

def _install_dir() -> Path:
    return Path.home() / "toolbox"


def _service_cli_args(args: argparse.Namespace) -> List[str]:
    cli = [
        "--server", args.server,
        "--inference-url", args.inference_url,
        "--listen-port", str(args.listen_port),
        "--max-concurrency", str(args.max_concurrency),
        "--interval", str(args.interval),
        "--model-refresh-sec", str(args.model_refresh_sec),
        "--health-refresh-sec", str(args.health_refresh_sec),
        "--worker-name", args.worker_name or "",
    ]
    if args.verify_ssl:
        cli.append("--verify-ssl")
    if args.ca_cert:
        cli.extend(["--ca-cert", args.ca_cert])
    return cli


def install_background_service(args: argparse.Namespace) -> int:
    src_script = Path(__file__).resolve()

    if os.name == "nt":
        install_dir = _install_dir()
        install_dir.mkdir(parents=True, exist_ok=True)
        dest_script = install_dir / "llm_worker.py"
        if src_script != dest_script:
            shutil.copy2(src_script, dest_script)
        sdk_src = _THIS_DIR / "worker_sdk.py"
        dest_sdk = install_dir / "worker_sdk.py"
        if sdk_src.is_file() and sdk_src != dest_sdk:
            shutil.copy2(sdk_src, dest_sdk)

        # Keep API keys out of the scheduled-task command line.
        env_file = install_dir / "worker.env"
        env_lines = [f"TOOLBOX_API_KEY={args.api_key}"]
        inference_key = (args.inference_api_key or "").strip()
        if inference_key:
            env_lines.append(f"LLM_INFERENCE_API_KEY={inference_key}")
        env_file.write_text("\n".join(env_lines) + "\n", encoding="utf-8")

        py_exe = Path(sys.executable)
        pythonw = py_exe.with_name("pythonw.exe")
        runner = str(pythonw if pythonw.is_file() else py_exe)

        cli_args = _service_cli_args(args)
        inner = subprocess.list2cmdline([runner, str(dest_script)] + cli_args)
        wrapper = install_dir / WINDOWS_WRAPPER_NAME
        wrapper.write_text(
            "@echo off\r\n"
            "setlocal\r\n"
            f"for /f \"usebackq tokens=1,* delims==\" %%K in (\"{env_file}\") do set \"%%K=%%V\"\r\n"
            f"{inner}\r\n",
            encoding="utf-8",
        )

        create_cmd = [
            "schtasks.exe",
            "/Create",
            "/F",
            "/SC",
            "ONSTART",  # start with the machine, no logon required
            "/RL", "HIGHEST",
            "/TN", WINDOWS_TASK_NAME,
            "/TR", f"cmd.exe /c \"{wrapper}\"",
        ]
        if args.service_password:
            create_cmd.extend(["/RU", os.environ.get("USERNAME") or "SYSTEM", "/RP", args.service_password])
        else:
            print(
                "[WARN] --service-password not provided; task registered without stored credentials "
                "and may not run at boot.",
                file=sys.stderr,
            )

        res = subprocess.run(create_cmd, capture_output=True, text=True)
        if res.returncode != 0:
            print(
                f"[ERROR] Failed to register Scheduled Task: {res.stderr.strip() or res.stdout.strip()}",
                file=sys.stderr,
            )
            return 1
        subprocess.run(["schtasks.exe", "/Run", "/TN", WINDOWS_TASK_NAME], capture_output=True)
        print(f"[OK] Installed and started Windows Scheduled Task '{WINDOWS_TASK_NAME}' -> {dest_script}")
        return 0

    if hasattr(os, "geteuid") and os.geteuid() != 0:
        print("[ERROR] --install-service on Linux requires root (re-run with sudo).", file=sys.stderr)
        return 1

    install_dir = Path("/opt/toolbox-llm-worker")
    install_dir.mkdir(parents=True, exist_ok=True)
    dest_script = install_dir / "llm_worker.py"
    if src_script != dest_script:
        shutil.copy2(src_script, dest_script)
        os.chmod(dest_script, 0o755)
    sdk_src = _THIS_DIR / "worker_sdk.py"
    if sdk_src.is_file():
        shutil.copy2(sdk_src, install_dir / "worker_sdk.py")

    env_file = install_dir / "worker.env"
    env_lines = [f"TOOLBOX_API_KEY={args.api_key}"]
    inference_key = (args.inference_api_key or "").strip()
    if inference_key:
        env_lines.append(f"LLM_INFERENCE_API_KEY={inference_key}")
    env_file.write_text("\n".join(env_lines) + "\n", encoding="utf-8")
    os.chmod(env_file, 0o600)

    import shlex
    cli_args = _service_cli_args(args)
    exec_args = " ".join(shlex.quote(x) for x in ([sys.executable, str(dest_script)] + cli_args))
    unit_content = f"""[Unit]
Description=Web Toolbox LLM Worker (P2P bridge + direct Basalt inference registration)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
EnvironmentFile={env_file}
ExecStart={exec_args}
Nice=19
Restart=always
RestartSec=10

[Install]
WantedBy=multi-user.target
"""
    LINUX_UNIT_PATH.write_text(unit_content, encoding="utf-8")
    subprocess.run(["systemctl", "daemon-reload"], check=True)
    subprocess.run(["systemctl", "enable", "--now", LINUX_UNIT_NAME], check=True)
    print(f"[OK] Installed and started systemd service '{LINUX_UNIT_NAME}'")
    return 0


def uninstall_background_service() -> int:
    if os.name == "nt":
        res = subprocess.run(
            ["schtasks.exe", "/Delete", "/F", "/TN", WINDOWS_TASK_NAME],
            capture_output=True,
            text=True,
        )
        if res.returncode != 0:
            print(f"[WARN] Scheduled task removal output: {res.stderr.strip() or res.stdout.strip()}", file=sys.stderr)
            return 1
        wrapper = _install_dir() / WINDOWS_WRAPPER_NAME
        if wrapper.exists():
            try:
                wrapper.unlink()
            except OSError:
                pass
        print(f"[OK] Removed Windows Scheduled Task '{WINDOWS_TASK_NAME}'")
        return 0

    if hasattr(os, "geteuid") and os.geteuid() != 0:
        print("[ERROR] --uninstall-service on Linux requires root (re-run with sudo).", file=sys.stderr)
        return 1

    subprocess.run(["systemctl", "disable", "--now", LINUX_UNIT_NAME], capture_output=True)
    if LINUX_UNIT_PATH.exists():
        LINUX_UNIT_PATH.unlink()
    subprocess.run(["systemctl", "daemon-reload"], capture_output=True)
    print(f"[OK] Uninstalled systemd service '{LINUX_UNIT_NAME}'")
    return 0


# ============================================================
# Main loop
# ============================================================

def _build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description="Web Toolbox LLM Worker (P2P proxy + direct Basalt inference registration)")
    p.add_argument(
        "--server",
        default=os.environ.get("TOOLBOX_SERVER_URL", DEFAULT_SERVER_URL),
        help=f"Toolbox server base URL (default: {DEFAULT_SERVER_URL})",
    )
    p.add_argument(
        "--api-key",
        default=os.environ.get("TOOLBOX_API_KEY", ""),
        help="Shared Toolbox REST API key (or set TOOLBOX_API_KEY)",
    )
    p.add_argument(
        "--inference-url",
        default=os.environ.get("LLM_INFERENCE_URL", DEFAULT_INFERENCE_URL),
        help=f"Local OpenAI-compatible inference server base URL (default: {DEFAULT_INFERENCE_URL})",
    )
    p.add_argument(
        "--inference-api-key",
        default=os.environ.get("LLM_INFERENCE_API_KEY", ""),
        help="Bearer API key for the local inference server (e.g. Basalt's ~/.basalt/api-key); "
        "published to authenticated Toolbox clients via the llm-inference registration",
    )
    p.add_argument("--worker-name", default=None, help="Human-readable worker name (default: '<model> LLM Worker')")
    p.add_argument("--listen-host", default="0.0.0.0", help="P2P RPC listen host (default: 0.0.0.0)")
    p.add_argument("--listen-port", type=int, default=DEFAULT_LISTEN_PORT, help=f"P2P RPC listen port (default: {DEFAULT_LISTEN_PORT})")
    p.add_argument("--max-concurrency", type=int, default=8, help="Max concurrent proxied inference requests")
    p.add_argument("--interval", type=int, default=30, help="Heartbeat interval seconds (5-600)")
    p.add_argument(
        "--model-refresh-sec",
        type=int,
        default=DEFAULT_MODEL_REFRESH_SEC,
        help=f"Re-probe /v1/models every N seconds (0 disables; default: {DEFAULT_MODEL_REFRESH_SEC})",
    )
    p.add_argument(
        "--health-refresh-sec",
        type=int,
        default=DEFAULT_HEALTH_REFRESH_SEC,
        help=f"Re-probe backend /health every N seconds (0 disables; default: {DEFAULT_HEALTH_REFRESH_SEC})",
    )
    p.add_argument(
        "--no-public-endpoint",
        action="store_true",
        help="Do not advertise the public-scope endpoint for the inference backend",
    )
    p.add_argument(
        "--no-relay",
        action="store_true",
        help="Disable the reverse-channel relay loop (RPC through the web server for NAT-bound workers)",
    )
    p.add_argument("--verify-ssl", action="store_true", help="Verify central server TLS certificate")
    p.add_argument("--ca-cert", default=None, help="CA bundle for central server TLS verification")
    p.add_argument("--install-service", action="store_true", help="Install & start as boot-time auto-start service")
    p.add_argument("--uninstall-service", action="store_true", help="Remove installed background service")
    p.add_argument(
        "--service-password",
        default=os.environ.get("TOOLBOX_SERVICE_PASSWORD", ""),
        help="(Windows only) Account password for the ONSTART scheduled task",
    )
    p.add_argument("--quiet", action="store_true", help="Reduce log output")
    return p


def run_worker(args: argparse.Namespace) -> int:
    api_key = (args.api_key or os.environ.get("TOOLBOX_API_KEY") or "").strip()
    if not api_key:
        print("[ERROR] Missing API key. Pass --api-key <KEY> or set TOOLBOX_API_KEY.", file=sys.stderr)
        return 2

    models = probe_local_models(args.inference_url, verify_ssl=args.verify_ssl, api_key=args.inference_api_key)
    if not models:
        print(f"[ERROR] No models discovered at {args.inference_url}/v1/models", file=sys.stderr)
        return 3
    if not args.quiet:
        print(f"[LLMWorker] Discovered models: {', '.join(m['name'] for m in models)}")

    try:
        worker_rt = create_llm_worker_runtime(
            server_url=args.server,
            api_key=api_key,
            models=models,
            worker_name=args.worker_name,
            listen_host=args.listen_host,
            listen_port=args.listen_port,
            inference_url=args.inference_url,
            inference_api_key=args.inference_api_key,
            max_concurrency=args.max_concurrency,
            heartbeat_interval=args.interval,
            enable_relay=not args.no_relay,
            verify_ssl=args.verify_ssl,
            ca_cert=args.ca_cert,
            quiet=args.quiet,
        )
        backend_eps = build_backend_endpoints(
            args.inference_url,
            include_public=not args.no_public_endpoint,
        )
        inference_rt = create_llm_inference_runtime(
            server_url=args.server,
            api_key=api_key,
            models=models,
            inference_url=args.inference_url,
            inference_api_key=args.inference_api_key,
            heartbeat_interval=args.interval,
            extra_endpoints=backend_eps,
            verify_ssl=args.verify_ssl,
            ca_cert=args.ca_cert,
            quiet=args.quiet,
        )
    except Exception as exc:
        print(f"[ERROR] Failed to create worker runtimes: {exc}", file=sys.stderr)
        return 4

    stop_flag = threading.Event()

    def _on_signal(signum: int, _frame: Any) -> None:
        stop_flag.set()

    try:
        signal.signal(signal.SIGINT, _on_signal)
        signal.signal(signal.SIGTERM, _on_signal)
    except (ValueError, OSError):
        pass

    try:
        worker_rt.start(initial_status="serving", status_detail=f"serving {len(models)} model(s)")
        inference_rt.start(initial_status="serving", status_detail="basalt backend direct registration")
    except Exception as exc:
        print(f"[ERROR] Service Discovery registration failed: {exc}", file=sys.stderr)
        try:
            worker_rt.stop()
        except Exception:
            pass
        return 5

    model_refresh_sec = max(0, args.model_refresh_sec)
    health_refresh_sec = max(0, args.health_refresh_sec)
    last_model_probe = 0.0
    last_health_probe = 0.0
    try:
        while not stop_flag.is_set():
            stop_flag.wait(timeout=min(15, max(5, min(model_refresh_sec or 999999, health_refresh_sec or 999999))))
            if stop_flag.is_set():
                break
            now = time.monotonic()

            if model_refresh_sec and (now - last_model_probe) >= model_refresh_sec:
                last_model_probe = now
                try:
                    fresh = probe_local_models(args.inference_url, verify_ssl=args.verify_ssl, api_key=args.inference_api_key)
                    if fresh and fresh != list(worker_rt.capabilities.get("models") or []):
                        caps_update = {
                            "models": fresh,
                            "model_slugs": [str(m.get("slug") or _slugify(m.get("name"))) for m in fresh],
                            "backend": args.inference_url,
                        }
                        worker_rt.update_capabilities(caps_update)
                        inference_rt.update_capabilities(dict(caps_update))
                        if not args.quiet:
                            print(f"[LLMWorker] Model list refreshed: {', '.join(m['name'] for m in fresh)}")
                except Exception as exc:
                    if not args.quiet:
                        print(f"[LLMWorker] Model probe warning: {exc}", file=sys.stderr)

            if health_refresh_sec and (now - last_health_probe) >= health_refresh_sec:
                last_health_probe = now
                try:
                    health = probe_backend_health(args.inference_url, verify_ssl=args.verify_ssl, api_key=args.inference_api_key)
                    inference_rt.update_capabilities({"backend_health": health})
                    h_status = str(health.get("status") or "unknown")
                    detail = f"basalt backend: {h_status}"
                    if health.get("model"):
                        detail += f" ({health['model']})"
                    inference_rt.set_status(
                        "serving" if h_status in ("ok", "serving", "healthy") else "degraded",
                        status_detail=detail[:256],
                    )
                except Exception as exc:
                    if not args.quiet:
                        print(f"[LLMWorker] Health probe warning: {exc}", file=sys.stderr)
    finally:
        worker_rt.stop()
        inference_rt.stop()
    return 0


def main(argv: Optional[List[str]] = None) -> int:
    argv = list(sys.argv[1:] if argv is None else argv)
    parser = _build_parser()
    args = parser.parse_args(argv)

    if args.uninstall_service:
        return uninstall_background_service()
    if args.install_service:
        if not (args.api_key or os.environ.get("TOOLBOX_API_KEY")):
            print("[ERROR] --api-key is required with --install-service", file=sys.stderr)
            return 2
        return install_background_service(args)

    return run_worker(args)


if __name__ == "__main__":
    sys.exit(main())