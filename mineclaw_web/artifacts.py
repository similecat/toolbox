"""Disk-backed artifact storage helpers for Mineclaw uploads and generated files."""
from __future__ import annotations

import datetime
import hashlib
import os
import re
import uuid
from typing import Any, Dict, Optional

import db as job_db

MAX_ARTIFACT_BYTES = 100 * 1024 * 1024  # 100 MB
_UNSAFE_NAME_RE = re.compile(r'[<>:"/\\|?*\x00-\x1f]+')


def sanitize_filename(name: str) -> str:
    base = os.path.basename((name or "").replace("\\", "/")).strip()
    base = _UNSAFE_NAME_RE.sub("_", base).strip(" .")
    if not base or base in (".", ".."):
        return "artifact.bin"
    if len(base) > 180:
        stem, ext = os.path.splitext(base)
        base = stem[: max(1, 180 - len(ext))] + ext
    return base


def artifacts_root(project_root: str) -> str:
    root = os.path.join(project_root, "data", "mineclaw_artifacts")
    os.makedirs(root, exist_ok=True)
    return root


def save_artifact_bytes(
    *,
    project_root: str,
    user_id: int,
    filename: str,
    content_type: str,
    data: bytes,
    source: str = "user",
    artifact_id: Optional[str] = None,
) -> Dict[str, Any]:
    if len(data) > MAX_ARTIFACT_BYTES:
        raise ValueError(f"Artifact exceeds maximum size of {MAX_ARTIFACT_BYTES} bytes")
    art_id = (artifact_id or f"art_{uuid.uuid4().hex[:16]}").strip()
    safe_name = sanitize_filename(filename)
    user_dir = os.path.join(artifacts_root(project_root), str(int(user_id)))
    os.makedirs(user_dir, exist_ok=True)
    disk_path = os.path.join(user_dir, f"{art_id}_{safe_name}")
    with open(disk_path, "wb") as fh:
        fh.write(data)
    digest = hashlib.sha256(data).hexdigest()
    now = datetime.datetime.now(datetime.timezone.utc).isoformat()
    conn = job_db._get_conn()
    conn.execute(
        """
        INSERT OR REPLACE INTO mineclaw_artifacts
            (id, user_id, filename, content_type, size_bytes, sha256, disk_path, source, created_at)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
        """,
        (
            art_id,
            int(user_id),
            safe_name,
            content_type or "application/octet-stream",
            len(data),
            digest,
            disk_path,
            source,
            now,
        ),
    )
    conn.commit()
    return {
        "id": art_id,
        "user_id": int(user_id),
        "filename": safe_name,
        "content_type": content_type or "application/octet-stream",
        "size_bytes": len(data),
        "sha256": digest,
        "source": source,
        "created_at": now,
    }


def get_artifact(artifact_id: str) -> Optional[Dict[str, Any]]:
    conn = job_db._get_conn()
    row = conn.execute(
        "SELECT * FROM mineclaw_artifacts WHERE id = ?",
        (artifact_id,),
    ).fetchone()
    return dict(row) if row else None
