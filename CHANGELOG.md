# Changelog

All notable changes and bug fixes to Toolbox are documented in this file.

## [2026-12-15]

### Bug Fixes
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
