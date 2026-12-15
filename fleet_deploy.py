#!/usr/bin/env python3
"""fleet_deploy.py — orchestrates status detection and stop/upgrade/start
operations across every machine and service in the fleet.

The fleet definition lives in fleet.json (committed): which machines exist,
which services run on each, and how each service is managed (systemd unit,
launchd label, or none) plus its upgrade strategy.

Credentials (SSH user/password, sudo password, API keys) live in the
git-ignored secrets.json and are read via secrets_manager.

Usage:
    python fleet_deploy.py status                 # detect live status of every service on every machine
    python fleet_deploy.py stop   [--machine HOST] [--service NAME]
    python fleet_deploy.py start  [--machine HOST] [--service NAME]
    python fleet_deploy.py restart [--machine HOST] [--service NAME]
    python fleet_deploy.py upgrade [--machine HOST] [--service NAME] [--no-restart]
    python fleet_deploy.py all stop|upgrade|start [--machine HOST]

Exit code is non-zero if any operation failed.
"""
from __future__ import annotations

import argparse
import json
import os
import posixpath
import shlex
import subprocess
import sys
import time
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple

try:
    import paramiko
except ImportError:
    print("ERROR: paramiko is required (pip install paramiko)", file=sys.stderr)
    raise

import secrets_manager

PROJECT_ROOT = Path(__file__).resolve().parent
FLEET_FILE = PROJECT_ROOT / "fleet.json"

GREEN = "\033[0;32m"
RED = "\033[0;31m"
YELLOW = "\033[1;33m"
NC = "\033[0m"


def info(msg: str) -> None:
    print(f"{GREEN}[INFO]{NC} {msg}")


def warn(msg: str) -> None:
    print(f"{YELLOW}[WARN]{NC} {msg}")


def fail(msg: str) -> None:
    print(f"{RED}[FAIL]{NC} {msg}", file=sys.stderr)


# ---------------------------------------------------------------------------
# Fleet & secrets loading
# ---------------------------------------------------------------------------

def load_fleet() -> Dict[str, Any]:
    if not FLEET_FILE.is_file():
        raise RuntimeError(f"fleet.json not found at {FLEET_FILE}")
    data = json.loads(FLEET_FILE.read_text(encoding="utf-8"))
    if not isinstance(data.get("fleet"), dict) or not data["fleet"]:
        raise RuntimeError("fleet.json must contain a non-empty 'fleet' object")
    return data["fleet"]


# ---------------------------------------------------------------------------
# SSH transport
# ---------------------------------------------------------------------------

class MachineConn:
    """Paramiko SSH session with sudo-by-password support (Linux & macOS)."""

    def __init__(self, host: str, ssh_cfg: Dict[str, Any]) -> None:
        self.host = host
        self.username = ssh_cfg.get("username") or host
        self.password = ssh_cfg.get("password") or ""
        self.sudo_cfg = ssh_cfg.get("sudo") or {}
        self.sudo_method = (self.sudo_cfg.get("method") or "password").lower()
        self.sudo_password = self.sudo_cfg.get("password") or self.password
        self._client: Optional[paramiko.SSHClient] = None

    def __enter__(self) -> "MachineConn":
        self._client = paramiko.SSHClient()
        self._client.set_missing_host_key_policy(paramiko.AutoAddPolicy())
        self._client.connect(
            self.host,
            username=self.username,
            password=self.password,
            timeout=15,
            allow_agent=False,
            look_for_keys=False,
        )
        return self

    def __exit__(self, *exc: Any) -> None:
        if self._client is not None:
            self._client.close()
            self._client = None

    @property
    def client(self) -> paramiko.SSHClient:
        if self._client is None:
            raise RuntimeError("not connected")
        return self._client

    def run(self, command: str, *, timeout: int = 120) -> Tuple[int, str, str]:
        """Execute a command; return (exit_code, stdout, stderr)."""
        _, stdout, stderr = self.client.exec_command(command, timeout=timeout)
        out = stdout.read().decode("utf-8", errors="replace")
        err = stderr.read().decode("utf-8", errors="replace")
        rc = stdout.channel.recv_exit_status()
        return rc, out, err

    def sudo_run(self, command: str, *, timeout: int = 120) -> Tuple[int, str, str]:
        """Run a command with root privileges (sudo -S with password on stdin)."""
        if self.sudo_method == "none":
            return self.run(command, timeout=timeout)
        if self.sudo_method != "password":
            raise RuntimeError(f"Unsupported sudo method: {self.sudo_method!r}")
        quoted = shlex.quote(command)
        full = f"sudo -S -p '' sh -c {quoted}"
        # Feed the password via stdin by wrapping in printf; paramiko exec_command
        # has no stdin channel API, so embed it in the command itself.
        pw = self.sudo_password.replace("'", "'\\''")
        wrapped = f"printf '%s\\n' '{pw}' | {full}"
        return self.run(wrapped, timeout=timeout)

    def put_file(self, local_path: Path, remote_path: str) -> None:
        sftp = self.client.open_sftp()
        try:
            remote_dir = posixpath.dirname(remote_path)
            if remote_dir:
                try:
                    sftp.stat(remote_dir)
                except FileNotFoundError:
                    # Directory may require root; create via sudo.
                    self.sudo_run(f"mkdir -p {shlex.quote(remote_dir)}")
            sftp.put(str(local_path), remote_path)
        finally:
            sftp.close()


# ---------------------------------------------------------------------------
# Service status detection
# ---------------------------------------------------------------------------

def detect_service_status(conn: MachineConn, svc: Dict[str, Any]) -> Dict[str, str]:
    """Return {'state': ..., 'detail': ...} for one service entry."""
    manager = svc.get("manager", "none")
    name = svc.get("name", "?")

    if manager == "systemd":
        unit = svc.get("unit", name)
        rc, out, _ = conn.run(f"systemctl is-active {shlex.quote(unit)} 2>/dev/null; echo RC=$?")
        state = out.splitlines()[0].strip() if out else "unknown"
        if state == "active":
            rc2, out2, _ = conn.run(f"systemctl show {shlex.quote(unit)} -p ActiveEnterTimestamp --value")
            detail = f"since {out2.strip()}" if out2.strip() else "running"
        elif state in ("inactive", "failed"):
            rc2, out2, _ = conn.run(f"systemctl status {shlex.quote(unit)} --no-pager -n 1 2>/dev/null | tail -1")
            detail = out2.strip() or state
        else:
            detail = "unit not found"
        return {"state": state, "detail": detail}

    if manager == "launchd":
        label = svc.get("label", name)
        # launchctl print writes to stdout on success and to stderr (with
        # "Could not find service") on failure; check both streams.
        rc, out, err = conn.run(f"launchctl print system/{shlex.quote(label)}")
        combined = (out + "\n" + err).lower()
        if "could not find service" in combined or (rc != 0 and not out.strip()):
            return {"state": "not-loaded", "detail": f"launchd label {label} not found"}
        state = "unknown"
        pid = "-"
        for line in out.splitlines():
            key, _, val = line.strip().partition("=")
            key = key.strip()
            val = val.strip()
            if key == "state":
                state = val
            elif key == "pid":
                pid = val
        if state == "running":
            detail = f"pid {pid}"
        else:
            detail = state
        return {"state": state, "detail": detail}

    # manager == "none": best-effort process check
    proc_hint = svc.get("process_hint")
    if not proc_hint:
        return {"state": "n/a", "detail": "no service manager (passive)"}
    rc, out, _ = conn.run(f"pgrep -f {shlex.quote(proc_hint)} >/dev/null 2>&1 && echo running || echo stopped")
    state = out.strip() or "unknown"
    return {"state": state, "detail": "pgrep" if state == "running" else "not found via pgrep"}


def cmd_status(args: argparse.Namespace) -> int:
    fleet = load_fleet()
    secrets = secrets_manager.load_secrets()
    exit_code = 0

    for host, machine in fleet.items():
        if args.machine and args.machine != host:
            continue
        ssh_cfg = secrets_manager.get_ssh_entry(host, secrets=secrets)
        print(f"\n=== {host} ({machine.get('description', '')}) ===")
        if ssh_cfg is None:
            fail(f"No SSH credentials for {host} in secrets.json — skipping")
            exit_code = 1
            continue
        try:
            with MachineConn(host, ssh_cfg) as conn:
                rc, out, _ = conn.run("hostname; uname -sr")
                ident = out.strip().replace("\n", " / ")
                print(f"  host: {ident}")
                for svc in machine.get("services", []):
                    if args.service and args.service != svc.get("name"):
                        continue
                    st = detect_service_status(conn, svc)
                    color = GREEN if st["state"] in ("active", "running") else (RED if st["state"] == "failed" else YELLOW)
                    print(f"  {color}{svc.get('name', '?'):<24}{NC} {st['state']:<12} {st['detail']}")
                    if st["state"] == "failed":
                        exit_code = 1
        except Exception as exc:  # noqa: BLE001
            fail(f"{host}: connection/command error: {exc}")
            exit_code = 1

    return exit_code


# ---------------------------------------------------------------------------
# stop / start / restart
# ---------------------------------------------------------------------------

def _stop_start_one(
    conn: MachineConn,
    svc: Dict[str, Any],
    action: str,
) -> Tuple[bool, str]:
    """Execute stop|start|restart for a single service. Returns (ok, message)."""
    manager = svc.get("manager", "none")
    name = svc.get("name", "?")

    if manager == "systemd":
        unit = svc.get("unit", name)
        cmd = f"systemctl {action} {shlex.quote(unit)}"
        rc, out, err = conn.sudo_run(cmd)
        if rc != 0:
            return False, f"{name}: '{cmd}' failed: {(err or out).strip()}"
        if action in ("stop", "restart"):
            rc2, out2, _ = conn.run(f"systemctl is-active {shlex.quote(unit)}")
            if action == "stop" and out2.strip() == "active":
                return False, f"{name}: still active after stop"
        if action == "start":
            time.sleep(1)
            rc2, out2, _ = conn.run(f"systemctl is-active {shlex.quote(unit)}")
            if out2.strip() != "active":
                return False, f"{name}: not active after start (is-active={out2.strip()})"
        return True, f"{name}: {action} ok ({out2.strip() if action == 'start' else 'done'})"

    if manager == "launchd":
        label = svc.get("label", name)
        if action == "stop":
            cmd = f"launchctl bootout system/{shlex.quote(label)} 2>/dev/null || launchctl unload {shlex.quote(svc.get('plist', f'/Library/LaunchDaemons/{label}.plist'))}"
            rc, out, err = conn.sudo_run(cmd)
            # bootout returns non-zero if already unloaded; verify state instead.
            rc2, out2, _ = conn.run(f"launchctl print system/{shlex.quote(label)} 2>/dev/null")
            if "could not find service" not in out2.lower() and rc2 == 0 and "state = running" in out2:
                return False, f"{name}: still running after stop"
            return True, f"{name}: stop ok"
        if action == "start":
            plist = svc.get("plist", f"/Library/LaunchDaemons/{label}.plist")
            cmd = f"launchctl bootstrap system {shlex.quote(plist)} 2>/dev/null || launchctl load {shlex.quote(plist)}"
            rc, out, err = conn.sudo_run(cmd)
            time.sleep(1)
            rc2, out2, _ = conn.run(f"launchctl print system/{shlex.quote(label)} 2>/dev/null")
            if "state = running" not in out2:
                state_line = next((l.strip() for l in out2.splitlines() if l.strip().startswith("state")), "no state")
                return False, f"{name}: not running after start ({state_line})"
            return True, "start ok"
        # restart = stop + start
        ok1, msg1 = _stop_start_one(conn, svc, "stop")
        ok2, msg2 = _stop_start_one(conn, svc, "start")
        return ok1 and ok2, f"{name}: restart {'ok' if ok2 else 'FAILED'}"

    return False, f"{name}: manager {manager!r} does not support {action}"


def _iter_targets(fleet: Dict[str, Any], args: argparse.Namespace):
    for host, machine in fleet.items():
        if args.machine and args.machine != host:
            continue
        for svc in machine.get("services", []):
            if args.service and args.service != svc.get("name"):
                continue
            yield host, machine, svc


def _run_action(args: argparse.Namespace, action: str) -> int:
    fleet = load_fleet()
    secrets = secrets_manager.load_secrets()
    exit_code = 0
    for host, machine, svc in _iter_targets(fleet, args):
        ssh_cfg = secrets_manager.get_ssh_entry(host, secrets=secrets)
        if ssh_cfg is None:
            fail(f"{host}: no SSH credentials in secrets.json — skipping {svc.get('name')}")
            exit_code = 1
            continue
        info(f"{host} / {svc.get('name')}: {action}")
        try:
            with MachineConn(host, ssh_cfg) as conn:
                ok, msg = _stop_start_one(conn, svc, action)
        except Exception as exc:  # noqa: BLE001
            ok, msg = False, f"{svc.get('name')}: {exc}"
        if ok:
            info(msg)
        else:
            fail(msg)
            exit_code = 1
    return exit_code


def cmd_stop(args: argparse.Namespace) -> int:
    return _run_action(args, "stop")


def cmd_start(args: argparse.Namespace) -> int:
    return _run_action(args, "start")


def cmd_restart(args: argparse.Namespace) -> int:
    return _run_action(args, "restart")


# ---------------------------------------------------------------------------
# upgrade
# ---------------------------------------------------------------------------

def _upload_and_restart(conn: MachineConn, svc: Dict[str, Any], upgrade: Dict[str, Any], host: str) -> Tuple[bool, str]:
    up_type = upgrade.get("type", "none")
    name = svc.get("name", "?")

    if up_type == "none":
        return True, f"{name}: no automated upgrade (manual)"

    manager = svc.get("manager", "none")

    if up_type == "bash":
        # Run a repo bash script on the remote machine with sudo (e.g. redeploy.sh).
        script_rel = upgrade.get("script", "")
        if not script_rel:
            return False, f"{name}: upgrade.type=bash but no 'script' path given"
        local = PROJECT_ROOT / script_rel
        if not local.is_file():
            return False, f"{name}: upgrade script not found locally: {local}"
        # SAFETY: redeploy.sh --local rsyncs --delete from the script's own
        # directory. Uploading it alone would WIPE the remote app dir. Only
        # allow bash upgrades whose script is invoked in a mode that does not
        # rsync (or that rsyncs an explicitly provided, complete file set).
        args = upgrade.get("args", [])
        include_rel = upgrade.get("include") or []
        if "--local" in args and not include_rel:
            return False, (
                f"{name}: refusing to run '{script_rel} --local' without an 'include' list — "
                "the script would rsync --delete from its own (incomplete) temp directory and wipe the remote app"
            )
        # Upload the script plus every path listed in 'include' so the script
        # can rsync/reference sibling repo files on the remote machine.
        tmp_dir = f"/tmp/fleet_deploy_{os.getpid()}_{name}"
        rc0, _, err0 = conn.sudo_run(f"rm -rf {shlex.quote(tmp_dir)} && mkdir -p {shlex.quote(tmp_dir)} && chmod 777 {shlex.quote(tmp_dir)}")
        if rc0 != 0:
            return False, f"{name}: could not create temp dir {tmp_dir}: {(err0 or '').strip()}"
        conn.put_file(local, f"{tmp_dir}/{local.name}")
        for rel in include_rel:
            src = PROJECT_ROOT / rel
            if not src.is_file():
                conn.sudo_run(f"rm -rf {shlex.quote(tmp_dir)}")
                return False, f"{name}: include file missing locally: {src}"
            conn.put_file(src, f"{tmp_dir}/{src.name}")
        extra_args = " ".join(shlex.quote(a) for a in args)
        cmd = f"bash {shlex.quote(tmp_dir + '/' + local.name)} {extra_args}".strip()
        rc, out, err = conn.sudo_run(cmd, timeout=600)
        conn.sudo_run(f"rm -rf {shlex.quote(tmp_dir)}")
        if rc != 0:
            tail = (err or out).strip()
            lines = [l for l in tail.splitlines() if l.strip()]
            msg = lines[-1] if lines else f"exit {rc}"
            return False, f"{name}: '{script_rel}' failed (exit {rc}): {msg}"
        return True, f"{name}: upgraded via {script_rel}"

    if up_type == "script":
        script_rel = upgrade.get("script", "")
        if not script_rel:
            return False, f"{name}: upgrade.type=script but no 'script' path given"
        local = PROJECT_ROOT / script_rel
        if not local.is_file():
            return False, f"{name}: upgrade script not found locally: {local}"

        if manager == "systemd":
            worker_dir = svc.get("worker_dir")
            if not worker_dir:
                return False, f"{name}: systemd upgrade requires 'worker_dir'"
            files = svc.get("worker_files") or [local.name]
            # Upload to a remote temp dir first, then sudo-install into the
            # root-owned worker dir. The temp dir itself is created via sudo
            # (world-writable) because the SSH user cannot mkdir at / root.
            tmp_dir = f"/tmp/fleet_deploy_{os.getpid()}_{name}"
            rc0, _, err0 = conn.sudo_run(f"rm -rf {shlex.quote(tmp_dir)} && mkdir -p {shlex.quote(tmp_dir)} && chmod 777 {shlex.quote(tmp_dir)}")
            if rc0 != 0:
                return False, f"{name}: could not create temp dir {tmp_dir}: {(err0 or '').strip()}"
            script_dir = local.parent
            for fname in files:
                # Resolve each worker file relative to the upgrade script's
                # directory (e.g. clients/llm_worker.py -> clients/worker_sdk.py),
                # falling back to the project root for explicit repo paths.
                src = script_dir / fname
                if not src.is_file():
                    src = PROJECT_ROOT / fname
                if not src.is_file():
                    src = local if fname == local.name else PROJECT_ROOT / script_rel.replace(local.name, fname)
                if not src.is_file():
                    return False, f"{name}: file to upload missing: {src}"
                conn.put_file(src, f"{tmp_dir}/{fname}")
                rc1, _, err1 = conn.sudo_run(f"install -m 755 {shlex.quote(tmp_dir + '/' + fname)} {shlex.quote(worker_dir + '/' + fname)}")
                if rc1 != 0:
                    return False, f"{name}: install {fname} failed: {(err1 or '').strip()}"
            conn.sudo_run(f"rm -rf {shlex.quote(tmp_dir)}")
            unit = svc.get("unit", name)
            rc, out, err = conn.sudo_run(f"systemctl restart {shlex.quote(unit)}")
            if rc != 0:
                return False, f"{name}: restart failed: {(err or out).strip()}"
            time.sleep(2)
            rc2, out2, _ = conn.run(f"systemctl is-active {shlex.quote(unit)}")
            if out2.strip() != "active":
                return False, f"{name}: not active after upgrade restart"
            return True, f"{name}: upgraded ({', '.join(files)}) and restarted"

        if manager == "launchd":
            agent_dir = svc.get("agent_dir")
            if not agent_dir:
                return False, f"{name}: launchd upgrade requires 'agent_dir'"
            # Upload to a remote temp dir created via sudo (world-writable),
            # then sudo-install into the root-owned agent dir.
            tmp_dir = f"/tmp/fleet_deploy_{os.getpid()}_{name}"
            rc0, _, err0 = conn.sudo_run(f"rm -rf {shlex.quote(tmp_dir)} && mkdir -p {shlex.quote(tmp_dir)} && chmod 777 {shlex.quote(tmp_dir)}")
            if rc0 != 0:
                return False, f"{name}: could not create temp dir {tmp_dir}: {(err0 or '').strip()}"
            conn.put_file(local, f"{tmp_dir}/{local.name}")
            rc1, _, err1 = conn.sudo_run(f"install -m 755 {shlex.quote(tmp_dir + '/' + local.name)} {shlex.quote(agent_dir + '/' + local.name)}")
            if rc1 != 0:
                return False, f"{name}: install {local.name} failed: {(err1 or '').strip()}"
            conn.sudo_run(f"rm -rf {shlex.quote(tmp_dir)}")
            label = svc.get("label", name)
            plist = svc.get("plist", f"/Library/LaunchDaemons/{label}.plist")
            conn.sudo_run(f"launchctl kickstart -k system/{shlex.quote(label)} 2>/dev/null || "
                          f"(launchctl bootout system/{shlex.quote(label)} 2>/dev/null; "
                          f"launchctl bootstrap system {shlex.quote(plist)})")
            time.sleep(2)
            rc2, out2, _ = conn.run(f"launchctl print system/{shlex.quote(label)} 2>/dev/null")
            if "state = running" not in out2:
                state_line = next((l.strip() for l in out2.splitlines() if l.strip().startswith("state")), "no state")
                return False, f"{name}: not running after upgrade restart ({state_line})"
            return True, f"{name}: upgraded ({local.name}) and restarted"

        return False, f"{name}: upgrade manager {manager!r} not supported for script upgrades"

    if up_type == "go_binary":
        module_dir = PROJECT_ROOT / (upgrade.get("module_dir") or "")
        pkg = upgrade.get("package") or "."
        bin_name = upgrade.get("binary_name") or name
        worker_dir = svc.get("worker_dir")
        if not module_dir.is_dir():
            return False, f"{name}: Go module dir not found locally: {module_dir}"
        if not worker_dir:
            return False, f"{name}: go_binary upgrade requires 'worker_dir'"

        # Determine target GOOS/GOARCH from remote uname
        rc_u, out_u, _ = conn.run("uname -s; uname -m")
        u_lines = [l.strip().lower() for l in out_u.splitlines() if l.strip()]
        goos = "darwin" if (u_lines and "darwin" in u_lines[0]) else "linux"
        arch_raw = u_lines[1] if len(u_lines) > 1 else "x86_64"
        goarch = "arm64" if arch_raw in ("arm64", "aarch64") else "amd64"

        import tempfile
        with tempfile.TemporaryDirectory(prefix="fleet_go_") as local_tmp:
            local_bin = Path(local_tmp) / bin_name
            env = os.environ.copy()
            env["GOOS"] = goos
            env["GOARCH"] = goarch
            env["CGO_ENABLED"] = "0"
            info(f"{host} / {name}: cross-compiling {pkg} for {goos}/{goarch}...")
            proc = subprocess.run(
                ["go", "build", "-trimpath", "-ldflags=-s -w", "-o", str(local_bin), pkg],
                cwd=str(module_dir),
                env=env,
                capture_output=True,
                text=True,
            )
            if proc.returncode != 0:
                return False, f"{name}: go build failed: {(proc.stderr or proc.stdout).strip()}"

            tmp_dir = f"/tmp/fleet_deploy_{os.getpid()}_{name}"
            rc0, _, err0 = conn.sudo_run(
                f"rm -rf {shlex.quote(tmp_dir)} && mkdir -p {shlex.quote(tmp_dir)} && chmod 777 {shlex.quote(tmp_dir)}"
            )
            if rc0 != 0:
                return False, f"{name}: could not create temp dir {tmp_dir}: {(err0 or '').strip()}"

            conn.put_file(local_bin, f"{tmp_dir}/{bin_name}")
            conn.sudo_run(f"mkdir -p {shlex.quote(worker_dir)} {shlex.quote(worker_dir + '/data')}")
            rc1, _, err1 = conn.sudo_run(
                f"install -m 755 {shlex.quote(tmp_dir + '/' + bin_name)} {shlex.quote(worker_dir + '/' + bin_name)}"
            )
            conn.sudo_run(f"rm -rf {shlex.quote(tmp_dir)}")
            if rc1 != 0:
                return False, f"{name}: install {bin_name} failed: {(err1 or '').strip()}"

        # Provision default mineclaw.yaml & systemd unit on first install
        if upgrade.get("config_template") == "mineclaw":
            cfg_remote = f"{worker_dir}/mineclaw.yaml"
            rc_c, _, _ = conn.sudo_run(f"test -f {shlex.quote(cfg_remote)}")
            if rc_c != 0:
                sec = secrets_manager.load_secrets()
                tb = (sec.get("api_keys") or {}).get("toolbox_web") or {}
                server_url = tb.get("server") or "https://byang.japaneast.cloudapp.azure.com"
                api_key = tb.get("api_key") or ""
                yaml_body = (
                    f"server_url: {json.dumps(server_url)}\n"
                    f"api_key: {json.dumps(api_key)}\n"
                    f"verify_ssl: false\n"
                    f"data_dir: {json.dumps(worker_dir + '/data')}\n"
                    f"worker_name: \"Mineclaw Agent\"\n"
                    f"heartbeat_interval_sec: 30\n"
                    f"relay_workers: 4\n"
                )
                b64_yaml = __import__("base64").b64encode(yaml_body.encode("utf-8")).decode("ascii")
                conn.sudo_run(
                    f"echo {shlex.quote(b64_yaml)} | base64 -d > {shlex.quote(cfg_remote)} && chmod 600 {shlex.quote(cfg_remote)}"
                )
                info(f"{host} / {name}: created {cfg_remote}")

            if manager == "systemd":
                unit = svc.get("unit", name)
                unit_path = f"/etc/systemd/system/{unit}.service"
                rc_ufile, _, _ = conn.sudo_run(f"test -f {shlex.quote(unit_path)}")
                if rc_ufile != 0:
                    unit_body = (
                        f"[Unit]\n"
                        f"Description=Mineclaw Autonomous AI Agent\n"
                        f"After=network-online.target\n"
                        f"Wants=network-online.target\n\n"
                        f"[Service]\n"
                        f"Type=simple\n"
                        f"WorkingDirectory={worker_dir}\n"
                        f"ExecStart={worker_dir}/{bin_name} --config {cfg_remote}\n"
                        f"Restart=always\n"
                        f"RestartSec=5\n\n"
                        f"[Install]\n"
                        f"WantedBy=multi-user.target\n"
                    )
                    b64_unit = __import__("base64").b64encode(unit_body.encode("utf-8")).decode("ascii")
                    conn.sudo_run(
                        f"echo {shlex.quote(b64_unit)} | base64 -d > {shlex.quote(unit_path)} "
                        f"&& systemctl daemon-reload && systemctl enable {shlex.quote(unit)}"
                    )
                    info(f"{host} / {name}: installed systemd unit {unit_path}")

        if manager == "systemd":
            unit = svc.get("unit", name)
            rc, out, err = conn.sudo_run(f"systemctl restart {shlex.quote(unit)}")
            if rc != 0:
                return False, f"{name}: restart failed: {(err or out).strip()}"
            time.sleep(2)
            rc2, out2, _ = conn.run(f"systemctl is-active {shlex.quote(unit)}")
            if out2.strip() != "active":
                return False, f"{name}: not active after upgrade restart (is-active={out2.strip()})"
            return True, f"{name}: cross-compiled ({goos}/{goarch}), installed, and restarted"

        return True, f"{name}: cross-compiled ({goos}/{goarch}) and installed to {worker_dir}/{bin_name}"

    return False, f"{name}: unknown upgrade type {up_type!r}"


def cmd_upgrade(args: argparse.Namespace) -> int:
    fleet = load_fleet()
    secrets = secrets_manager.load_secrets()
    exit_code = 0
    for host, machine, svc in _iter_targets(fleet, args):
        ssh_cfg = secrets_manager.get_ssh_entry(host, secrets=secrets)
        if ssh_cfg is None:
            fail(f"{host}: no SSH credentials in secrets.json — skipping {svc.get('name')}")
            exit_code = 1
            continue
        upgrade = svc.get("upgrade") or {}
        info(f"{host} / {svc.get('name')}: upgrade ({upgrade.get('type', 'none')})")
        try:
            with MachineConn(host, ssh_cfg) as conn:
                ok, msg = _upload_and_restart(conn, svc, upgrade, host)
        except Exception as exc:  # noqa: BLE001
            ok, msg = False, f"{svc.get('name')}: {exc}"
        if ok:
            info(msg)
        else:
            fail(msg)
            exit_code = 1
    return exit_code


# ---------------------------------------------------------------------------
# all <action>
# ---------------------------------------------------------------------------

def cmd_all(args: argparse.Namespace) -> int:
    if args.all_action not in ("stop", "upgrade", "start"):
        fail(f"unknown all-action {args.all_action!r}")
        return 2
    sub = argparse.Namespace(machine=args.machine, service=None)
    if args.all_action == "stop":
        return cmd_stop(sub)
    if args.all_action == "start":
        return cmd_start(sub)
    return cmd_upgrade(sub)


# ---------------------------------------------------------------------------
# CLI
# ---------------------------------------------------------------------------

def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Fleet-wide service status/stop/upgrade/start orchestrator (see fleet.json)."
    )
    sub = parser.add_subparsers(dest="command", required=True)

    def add_filters(p: argparse.ArgumentParser) -> None:
        p.add_argument("--machine", help="Only operate on this machine host/key from fleet.json")
        p.add_argument("--service", help="Only operate on this service name")

    p_status = sub.add_parser("status", help="Detect live status of all services on all machines")
    add_filters(p_status)
    p_status.set_defaults(func=cmd_status)

    for name, func in (("stop", cmd_stop), ("start", cmd_start), ("restart", cmd_restart), ("upgrade", cmd_upgrade)):
        p = sub.add_parser(name, help=f"{name} services (optionally filtered)")
        add_filters(p)
        p.set_defaults(func=func)

    p_all = sub.add_parser("all", help="Run stop|upgrade|start across the entire fleet")
    p_all.add_argument("all_action", choices=["stop", "upgrade", "start"])
    p_all.add_argument("--machine", help="Only operate on this machine")
    p_all.set_defaults(func=cmd_all)

    return parser


def main(argv: Optional[List[str]] = None) -> int:
    args = build_parser().parse_args(argv)
    try:
        return args.func(args)
    except (secrets_manager.SecretsError, RuntimeError) as exc:
        fail(str(exc))
        return 1


if __name__ == "__main__":
    sys.exit(main())