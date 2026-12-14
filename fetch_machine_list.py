"""Fetch the latest machine list from the Toolbox server and cache it locally.

Credentials (server host, shared API key) are read from the git-ignored
secrets.json via secrets_manager. The result is written to secrets.json under
"machine_list" (alongside the SSH credentials and API keys) and to a
human-readable machine_list.json snapshot with a UTC timestamp.

Usage:
    python fetch_machine_list.py
    python fetch_machine_list.py --server https://byang.japaneast.cloudapp.azure.com
"""
from __future__ import annotations

import argparse
import datetime
import json
import os
import sys
import urllib.error
import urllib.request
from typing import Any, Dict

import secrets_manager

MACHINE_LIST_SNAPSHOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "machine_list.json")


def verify_secrets_file() -> None:
    """Sanity-check that secrets.json parses and holds the expected sections."""
    data = secrets_manager.load_secrets()
    if not data.get("servers") or not data.get("api_keys"):
        raise secrets_manager.SecretsError(
            "secrets.json is missing the 'servers' or 'api_keys' section"
        )


def fetch_machine_list(server: str, api_key: str, *, timeout: float = 20.0, verify_ssl: bool = True) -> Dict[str, Any]:
    """GET /api/machines from the Toolbox server and return the parsed JSON.

    verify_ssl=False disables TLS verification (needed for the production
    server's self-signed certificate, same convention as clients/*.py).
    """
    url = server.rstrip("/") + "/api/machines"
    req = urllib.request.Request(url, headers={"X-API-Key": api_key})
    if verify_ssl:
        ctx = None
    else:
        import ssl
        ctx = ssl.create_default_context()
        ctx.check_hostname = False
        ctx.verify_mode = ssl.CERT_NONE
    with urllib.request.urlopen(req, timeout=timeout, context=ctx) as resp:
        return json.loads(resp.read().decode("utf-8"))


def save_machine_list(data: Dict[str, Any], *, source_server: str) -> Dict[str, Any]:
    """Persist the machine list next to the secrets (both files are git-ignored)."""
    fetched_at = datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="seconds").replace("+00:00", "Z")
    snapshot = {
        "fetched_at": fetched_at,
        "source_server": source_server,
        "machines": data.get("machines", []),
        "summary": data.get("summary", {}),
    }
    with open(MACHINE_LIST_SNAPSHOT, "w", encoding="utf-8") as f:
        json.dump(snapshot, f, indent=2, ensure_ascii=False)
        f.write("\n")

    # Also stash the machine list inside secrets.json so SSH creds, API keys,
    # and the machine inventory live together in one git-ignored file.
    secrets = secrets_manager.load_secrets()
    secrets["machine_list"] = snapshot
    with open(secrets_manager.SECRETS_FILE, "w", encoding="utf-8") as f:
        json.dump(secrets, f, indent=2, ensure_ascii=False)
        f.write("\n")
    return snapshot


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description="Fetch the latest machine list and cache it locally.")
    parser.add_argument(
        "--server",
        default="https://byang.japaneast.cloudapp.azure.com",
        help="Toolbox server base URL (default: production Azure VM)",
    )
    parser.add_argument("--verify-ssl", action="store_true",
                        help="Enforce strict TLS certificate verification "
                             "(default: disabled, because production uses a self-signed cert)")
    args = parser.parse_args(argv)

    verify_secrets_file()
    secrets = secrets_manager.load_secrets()
    api_key = secrets_manager.get_api_key("toolbox_web", secrets=secrets)
    if not api_key:
        print("ERROR: no 'toolbox_web' api_key found in secrets.json", file=sys.stderr)
        return 1

    try:
        data = fetch_machine_list(args.server, api_key, verify_ssl=args.verify_ssl)
    except urllib.error.HTTPError as exc:
        print(f"ERROR: server returned HTTP {exc.code}: {exc.reason}", file=sys.stderr)
        return 1
    except (urllib.error.URLError, OSError) as exc:
        print(f"ERROR: could not reach {args.server}: {exc}", file=sys.stderr)
        return 1

    snapshot = save_machine_list(data, source_server=args.server)
    summary = snapshot.get("summary", {})
    print(f"Fetched {summary.get('total', len(snapshot['machines']))} machines "
          f"({summary.get('healthy', 0)} healthy, {summary.get('unhealthy', 0)} unhealthy, "
          f"{summary.get('unresponsive', 0)} unresponsive, {summary.get('offline', 0)} offline) "
          f"at {snapshot['fetched_at']}")
    for m in snapshot["machines"]:
        print(f"  - {m['machine_name']:<32} ipv4={m.get('ipv4') or '-':<16} "
              f"status={m.get('effective_status'):<12} last_heartbeat={m.get('last_heartbeat_at')}")
    print(f"Saved snapshot to machine_list.json and embedded it in secrets.json")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())