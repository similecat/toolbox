"""Central secrets manager for SSH credentials and API keys.

All secrets live in secrets.json at the project root (never committed; it is
git-ignored). Load them via load_secrets() or the convenience helpers
get_ssh_entry(), get_api_key(), and iter_servers().
"""
from __future__ import annotations

import json
import os
import re
from typing import Any, Dict, Iterator, Optional, Tuple

_ROOT = os.path.dirname(os.path.abspath(__file__))
# Support both importing as a top-level module and as a `clients` package module.
if os.path.isfile(os.path.join(_ROOT, "secrets.json")):
    SECRETS_FILE = os.path.join(_ROOT, "secrets.json")
else:
    SECRETS_FILE = os.path.join(os.path.dirname(_ROOT), "secrets.json")


class SecretsError(RuntimeError):
    """Raised when secrets.json is missing, unreadable, or invalid."""


def _parse_secrets_text(text: str, secrets_path: str) -> Dict[str, Any]:
    """Parse JSON; if comments are present, strip line comments first and retry."""
    try:
        return json.loads(text)
    except json.JSONDecodeError as exc:
        if "#" not in text:
            raise SecretsError(f"Secrets file {secrets_path} is not valid JSON: {exc}") from exc
        stripped_lines = []
        for line in text.splitlines():
            # Only strip '#' when it appears at line start or after whitespace-only prefix.
            if re.match(r"^\s*#", line):
                continue
            stripped_lines.append(line)
        try:
            return json.loads("\n".join(stripped_lines))
        except json.JSONDecodeError as exc2:
            raise SecretsError(
                f"Secrets file {secrets_path} is not valid JSON: {exc2}"
            ) from exc2


def load_secrets(path: Optional[str] = None) -> Dict[str, Any]:
    """Parse and return the secrets dictionary from secrets.json.

    The file may contain full-line '#' comments, which are stripped before
    parsing so the secrets file stays human-annotated.
    """
    secrets_path = path or SECRETS_FILE
    if not os.path.isfile(secrets_path):
        raise SecretsError(
            f"Secrets file not found: {secrets_path}. "
            "Create it with 'servers' and 'api_keys' sections (see secrets.example.json)."
        )
    with open(secrets_path, "r", encoding="utf-8") as f:
        data = _parse_secrets_text(f.read(), secrets_path)
    if not isinstance(data, dict):
        raise SecretsError("Secrets file must contain a JSON object")
    return data


def get_ssh_entry(host: str, *, secrets: Optional[Dict[str, Any]] = None) -> Optional[Dict[str, Any]]:
    """Return the SSH credential record (username/password) for host, or None."""
    data = secrets if secrets is not None else load_secrets()
    entry = (data.get("servers") or {}).get(host)
    if not isinstance(entry, dict):
        return None
    ssh = entry.get("ssh")
    return dict(ssh) if isinstance(ssh, dict) else None


def get_api_key(name: str, *, secrets: Optional[Dict[str, Any]] = None) -> Optional[str]:
    """Return the API key value stored under api_keys[name].api_key, or None."""
    data = secrets if secrets is not None else load_secrets()
    record = (data.get("api_keys") or {}).get(name)
    if isinstance(record, dict):
        key = record.get("api_key")
        if key:
            return str(key)
    return None


def iter_servers(*, secrets: Optional[Dict[str, Any]] = None) -> Iterator[Tuple[str, Dict[str, Any]]]:
    """Yield (host, entry_dict) for every configured server."""
    data = secrets if secrets is not None else load_secrets()
    servers = data.get("servers") or {}
    for host, entry in servers.items():
        if isinstance(entry, dict):
            yield host, entry