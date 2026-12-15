# Changelog

All notable changes and bug fixes to Toolbox are documented in this file.

## [2026-12-15]

### Bug Fixes
- **Mineclaw large file (PDF) download timeout & misleading Relay `context deadline exceeded` error (`mineclaw/internal/artifacts/store.go`, `mineclaw/internal/llm/transport.go`, `mineclaw_web/blueprint.py`)**
  - **Root cause**: Downloading large user-uploaded files (e.g., 12 MB PDF) from Azure Japan East to a worker in China over a single cross-border TCP stream (~25 KB/s) took longer than the 120s artifact client timeout and exhausted the 180s `/api/mineclaw/chat` relay deadline. When the expired context reached the next LLM step, `llm.Transport.DoChat` did not short-circuit on `ctx.Err() != nil`, so it attempted every endpoint and finally reported the Relay URL with `context deadline exceeded`.
  - **Fix**: Enabled HTTP Range (`conditional=True`, `Accept-Ranges: bytes`, `HEAD` support) on `worker_artifact_download` and `api_artifact_download`; implemented 6-way parallel 1 MB Range chunked downloads with per-chunk retry and a 5-minute timeout in `mineclaw/internal/artifacts/store.go` (fixing the download URL from `/api/mineclaw/artifacts/<id>/download` to `/api/mineclaw/artifacts/<id>`); increased `/api/mineclaw/chat` relay timeout to 300s; and added `ctx.Err() != nil` short-circuiting in `llm.Transport.DoChat` before each endpoint and before Relay fallback so cancelled contexts neither trip circuit breakers nor produce misleading Relay errors.
- **Mineclaw skipping `127.0.0.1` loopback for same-machine LLM workers (`mineclaw/internal/llm/discovery.go`, `mineclaw/internal/llm/transport.go`)**
  - **Root cause**: When `machine_id` was unset in `mineclaw.yaml`, `RankEndpoints` treated `sameMachine = false`, filtering out `loopback` (`127.0.0.1:8080`) endpoints and falling back to LAN IPv4 (`192.168.x.x`).
  - **Fix**: Added `host_name` to `PeerDescriptor` and matched `os.Hostname()` against `peer.HostName` as a same-machine fallback so co-located LLM workers are reached directly over `127.0.0.1` loopback first.
- **Mineclaw chat replies not appearing until manual page refresh (`templates/mineclaw.html`)**
  - **Root cause**: When `/api/mineclaw/chat` timed out or returned HTTP 500, `sendMessage()` only appended the error text without reloading the session from SQLite, hiding assistant/tool turns that Mineclaw had already persisted.
  - **Fix**: Added a live `"Thinking & running tools..."` status bubble, artifact download chips on assistant messages, and automatic `loadSessions()` + `openSession()` refresh on both success and error responses.
- **Chinese/Unicode filenames stripped on Mineclaw artifact upload (`mineclaw_web/artifacts.py`, `mineclaw_web/blueprint.py`, `mineclaw/internal/artifacts/store.go`)**
  - **Root cause**: `sanitize_filename()` replaced all non-ASCII characters (`[^A-Za-z0-9._-]`) with `_`, turning `三年级第一学期期末测试卷.pdf` into `pdf` without its extension.
  - **Fix**: Preserved Unicode/CJK characters and file extensions in `sanitize_filename()`, URL-encoded `X-Artifact-Filename` in HTTP headers, and decoded it on download in Go.
- **LLM Worker frequent `unhealthy` flapping & Chat "model unavailable" (`clients/worker_sdk.py`)**
  - **Root cause**: `ToolboxWorkerRuntime._relay_loop()` and `_heartbeat_loop()` shared a single `_ControlPlaneClient` (`self._control`) guarded by one mutex (`self._lock`). Because `/api/services/relay/poll?wait_sec=25` held that lock for up to 25 seconds per long-poll (and immediately re-acquired it on the next iteration), `_heartbeat_loop` was regularly starved for 50+ seconds—exceeding the 45-second `unhealthy_threshold_sec`, triggering HTTP `428` re-registrations, and causing Chat to find no healthy `llm-worker` peers.
  - **Fix**: Added a dedicated `_ControlPlaneClient` (`self._relay_control`, closed in `stop()`) for `_relay_loop()` and `poll_relay_once()` (with automatic fallback to `self._control` when tests inject a custom WSGI transport), isolating relay long-polls from heartbeats and registration calls.
- **Mineclaw UI showing "Agent is offline" while `toolbox-mineclaw` was serving (`service_discovery/store.py`, `mineclaw/internal/mesh/runtime.go`)**
  - **Root cause**: `compute_worker_view()` in `service_discovery/store.py` required `len(rec["endpoints"]) > 0` for `is_routable`, and Mineclaw's Go `mesh.Runtime.Register()` did not advertise `transport: ["relay"]` or its registered `operations` in `capabilities`. As a result, `discover_service_peers("mineclaw")` (used by `/api/mineclaw/status` and relay dispatch) returned no peers even when the worker was healthy and serving.
  - **Fix**: Updated `compute_worker_view()` so healthy serving workers advertising `"relay"` in `capabilities.transport` are marked `is_routable = True` even behind NAT without direct P2P endpoints, and updated `mineclaw/internal/mesh/runtime.go` to populate `capabilities.transport` (`["relay"]` or `["p2p", "relay"]`) and `capabilities.operations` on registration.
- **Nginx location `sed` delimiter collision in `redeploy.sh`**
  - **Root cause**: The `sed` replacement updating `/etc/nginx/sites-available/toolbox` used `|` as delimiter, colliding with `|` inside the regex `api/services/relay/|peer/v1/proxy/)`.
  - **Fix**: Switched the `sed` delimiter to `#`.

### Added
- **Mineclaw Autonomous AI Assistant (`mineclaw/`, `mineclaw_web/`, `templates/mineclaw.html`, `db.py`)**
  - Standalone Go agent (`mineclaw/cmd/mineclaw`) with SQLite persistence, Service Discovery + Relay mesh runtime, P2P-first LLM transport, memory/report/artifact stores, built-in skills (files, web search, vision, PDF, stock analysis, novel writer), cron/interval/on-change/long-running scheduler, and multi-channel notifier.
  - Flask web portal (`/mineclaw`), Relay proxy APIs, per-user SSE stream (`/api/mineclaw/events`), artifact upload/download bridge, and worker-authenticated callbacks.
- **Fleet Deployment Support (`setup_nginx.sh`, `redeploy.sh`, `fleet.json`, `fleet_deploy.py`)**
  - Extended nginx no-buffering / 900s-timeout proxy location to cover `/api/mineclaw/` (SSE and long-running agent requests) and excluded `mineclaw/data/` from `rsync`.
  - Enabled `bash` (`redeploy.sh`) upgrades for `toolbox` on `byang.japaneast.cloudapp.azure.com` in `fleet.json`.
  - Added a `go_binary` upgrade handler in `fleet_deploy.py` and registered `toolbox-mineclaw` on `192.168.0.132` (`nick`) to cross-compile `mineclaw/cmd/mineclaw`, install binary/config/systemd unit, and restart the service.
