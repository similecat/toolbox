# Web Toolbox

A collection of useful web tools built with Python Flask, secured with **HTTPS transport encryption**, **email allow-listed user authentication**, and **shared REST API key access**.

## Features
- **HTTPS Encryption**: All web traffic and API payloads are encrypted over TLS (`TLSv1.2` / `TLSv1.3`). Self-signed certificates are generated automatically out of the box, and Nginx redirects all HTTP (`:80`) requests to HTTPS (`:443`).
- **Web Login & Email Allow-List**: Accessing any Toolbox webpage requires signing in. Only email addresses on the allow list (default: `bo.yang@hotmail.com`) can register an account or modify their password.
- **Admin Configuration (`/admin`)**: Admins can add/remove allow-listed email addresses, manage registered user roles/accounts, and view or rotate the shared REST API key.
- **Shared REST API Key**: External scripts and workers authenticate across **every** REST API service (`/api/tts/*` and `/api/github/download`) using a single shared default API key (`tbx-default-api-key-2026`, overridable via `TOOLBOX_API_KEY` or `/admin`).
- **GitHub Repo Downloader**: Download any public or private GitHub repository as a ZIP archive (Web UI & REST API).
- **Text to Voice**: Submit English or Chinese text for asynchronous VibeVoice speech synthesis and download completed audio files.
- **Machine Discovery (`/machines` & `/api/machines/*`)**: Cross-platform Linux & Windows machine status inventory reporting IPv4, IPv6, and serving status over persistent HTTPS Keep-Alive heartbeats (`60s` pulse, `>90s` unhealthy, `>180s` unresponsive).
- **Worker & Service Discovery + Direct P2P Mesh (`/services` & `/api/services/*`)**: Mandatory registration & lease enforcement (`X-Worker-Id` + `X-Worker-Lease`) for all existing and future worker services, live health & statistical telemetry dashboard (with 5-minute rollup charts), and direct Worker-to-Worker Peer-to-Peer (P2P) RPC invocation via `clients/worker_sdk.py` without routing payloads through the central server.
- **Reverse-Channel RPC Relay (`/peer/v1/proxy/*` & `/api/services/relay/*`)**: NAT-bound backend workers (outbound-only connections to the web server) can still receive RPC calls. Callers POST to `/peer/v1/proxy/worker/<worker_id>/<op>` or `/peer/v1/proxy/service/<service_type>/<op>`; the server queues the request and delivers it over the worker's long-poll (`GET /api/services/relay/poll`); the worker executes the operation and posts the result back (`POST /api/services/relay/result`). Powers the Chat tool and EPUB quiz generation against the LLM worker fleet.
- **Chat (`/chat`)**: ChatGPT-like assistant. Conversations are persisted on the web server; each message is answered by relaying an OpenAI `proxy_chat` request to healthy `llm-worker` peers through the reverse-channel relay.

---

## Security & Authentication Architecture

### 1. HTTPS Transport Encryption
- **Production (Nginx + Gunicorn)**:
  - `setup_nginx.sh` generates a 2048-bit RSA self-signed X.509 certificate (`/etc/nginx/ssl/toolbox.crt` and `/etc/nginx/ssl/toolbox.key`, valid for 10 years with Subject Alternative Names for the server domain and `localhost`).
  - Nginx listens on port `80` solely to issue a `301 Moved Permanently` redirect to `https://$host$request_uri`, ensuring web content and credentials are never transferred in plaintext.
  - Nginx terminates TLS (`TLSv1.2` / `TLSv1.3`) on port `443` and proxies requests over a local Unix domain socket (`/run/gunicorn/toolbox.sock`) to Gunicorn, passing `X-Forwarded-Proto: https` (handled by Werkzeug `ProxyFix` in `app.py`).
  - Audio file downloads use Nginx `internal` locations (`/internal-audio/`) with `X-Accel-Redirect`, so Nginx streams large files directly from disk **only after** Flask verifies the user's session or API key.
- **Standalone / Local Development (`run.py` / `app.py`)**:
  - `ssl_utils.ensure_self_signed_cert()` automatically generates `instance/ssl/cert.pem` and `instance/ssl/key.pem` (using `cryptography` or `openssl`) if not already present, serving HTTPS directly from Flask.

### 2. Registration, Email Allow-List & Password Management
- **Database Tables (`data/toolbox.db` via `db.py`)**:
  - `allowed_emails`: Stores normalized lowercase email addresses permitted to register or change passwords. Seeded automatically on first initialization with **`bo.yang@hotmail.com`**.
  - `users`: Stores `id`, `email`, `password_hash` (hashed with Werkzeug's salted key-derivation `generate_password_hash`), `is_admin`, `created_at`, and `updated_at`.
  - `settings`: Persists global settings including the Flask `secret_key` and shared `api_key` across server restarts and redeployments.
- **Registration (`GET/POST /register`)**:
  - Normalizes the submitted email and checks `db.is_email_allowed(email)`. Non-allow-listed emails are rejected with `403 Forbidden`.
  - Enforces a minimum 8-character password and stores only the salted password hash.
  - When `bo.yang@hotmail.com` (or the first user when no admin exists) registers, `is_admin = 1` is granted automatically.
- **Modify Password (`GET/POST /change-password`)**:
  - Accessible both from the sign-in screen and while logged in.
  - Verifies **both** that the email is currently in `allowed_emails` (`403` if removed by an admin) **and** that `current_password` matches the stored hash (`401` if invalid) before updating `password_hash` and `updated_at`.
- **Admin Dashboard (`/admin`)**:
  - Restricted strictly to logged-in users with `is_admin == 1` (protected by CSRF tokens on all state-changing forms).
  - Allows admins to add/remove allow-listed emails, promote/revoke admin roles or delete user accounts, and view/update the shared REST API key.

### 3. How Web Login Works & How Login State Is Preserved Across Requests

```text
Browser                                     Nginx (HTTPS :443) & Flask (app.py)
  │                                                        │
  ├── 1. GET /text-to-voice (no cookie) ──────────────────►│ @app.before_request: no session
  │◄─ 302 Redirect -> /login?next=/text-to-voice ──────────┤
  │                                                        │
  ├── 2. POST /login (email + password over TLS) ─────────►│ Verify check_password_hash() against SQLite `users`
  │                                                        │ Create session = { user_id, pwd_updated_at }
  │                                                        │ Sign payload with persistent HMAC `secret_key`
  │◄─ 302 Redirect -> /text-to-voice ──────────────────────┤
  │   Set-Cookie: session=<signed_token>;                  │
  │               Secure; HttpOnly; SameSite=Lax;          │
  │               Max-Age=604800 (7 days)                  │
  │                                                        │
  ├── 3. GET /text-to-voice ──────────────────────────────►│ @app.before_request -> enforce_authentication():
  │   Cookie: session=<signed_token>                       │  a) Verify HMAC signature & 7-day expiration
  │                                                        │  b) Query SQLite `users` by `session["user_id"]`
  │                                                        │  c) Check `session["pwd_updated_at"] == user["updated_at"]`
  │◄─ 200 OK (rendered HTML, g.current_user populated) ────┤
  │                                                        │
  ├── 4. fetch('/api/tts/jobs') (same-origin JS) ─────────►│ Browser automatically attaches `Cookie: session=...`
  │   Cookie: session=<signed_token>                       │ Validated via `g.current_user` (no API key needed in JS)
  │◄─ 200 OK {"jobs": [...]} ──────────────────────────────┤
```

Step-by-step lifecycle of login state:

1. **Authentication (`POST /login` or `POST /register`)**:
   - Once credentials are verified, Flask clears any prior session state (`session.clear()`), marks the session permanent (`session.permanent = True`), and writes two fields into Flask's session dictionary:
     - `session["user_id"]`: The integer primary key of the authenticated user in `users`.
     - `session["pwd_updated_at"]`: The exact `updated_at` timestamp of the user record when the password was set.
2. **Cryptographic Signing & Cookie Storage (`Set-Cookie`)**:
   - Flask serializes and signs the session dictionary using `itsdangerous` HMAC signing with a 256-bit `secret_key` persisted in SQLite `settings` (or `TOOLBOX_SECRET_KEY` environment variable). Because `secret_key` is stored in `data/toolbox.db`, active user logins remain valid across Gunicorn restarts and `redeploy.sh` runs.
   - The signed token is returned to the browser in `Set-Cookie: session=...` with hardened cookie attributes:
     - **`Secure`**: The browser only sends the cookie over encrypted HTTPS connections (never over plain HTTP).
     - **`HttpOnly`**: JavaScript (`document.cookie`) cannot read the cookie, protecting session tokens against XSS.
     - **`SameSite=Lax`**: Protects against cross-site request forgery (CSRF) on cross-origin requests; admin actions additionally verify a per-session `csrf_token`.
     - **7-Day Lifetime**: Configured via `PERMANENT_SESSION_LIFETIME = timedelta(days=7)`.
3. **Automatic Reuse on Subsequent HTTP(S) Requests**:
   - The browser stores the `session` cookie and automatically includes `Cookie: session=<signed_token>` on every subsequent HTTPS request to the Toolbox origin—including page navigations (`GET /`, `/github-downloader`, `/text-to-voice`, `/admin`), form submissions (`POST /tts/submit`, `POST /download-repo`), file downloads (`GET /tts/download/<job_id>`), and in-page AJAX calls (`fetch('/api/tts/jobs')`).
4. **Default-Deny Per-Request Validation (`@app.before_request`)**:
   - On **every** incoming request, `enforce_authentication()` runs before the route handler:
     1. **Signature & Expiry Check**: Flask verifies the cookie's HMAC signature and `Max-Age`. Tampered or expired cookies are discarded immediately.
     2. **Live Database Lookup (`get_current_user()`)**: Flask looks up `session["user_id"]` in SQLite `users` and verifies `session["pwd_updated_at"] == user["updated_at"]`.
        - If an admin deletes a user account, the lookup returns `None` and the session is invalidated immediately on the very next request.
        - If the user modifies their password, `user["updated_at"]` changes—automatically invalidating any sessions on other browsers/devices while updating `pwd_updated_at` on the current session.
     3. **Access Control**: Unauthenticated requests to any non-public webpage are redirected (`302`) to `/login?next=<requested_path>`, returning the user to their original destination after signing in.
5. **Logout (`GET/POST /logout`)**:
   - Clears the session (`session.clear()`), instructing the browser to drop the cookie, and redirects to `/login`.

### 4. REST API Authentication (Shared Default API Key)
- All service REST APIs (`/api/tts/*` and `/api/github/download`) accept **either** an authenticated browser login session (for in-page UI calls) **or** the shared REST API key (for CLI scripts, workers, and integrations).
- **Default API Key**: `tbx-default-api-key-2026` (can be overridden at initial setup via `TOOLBOX_API_KEY` environment variable or rotated anytime in `/admin`).
- **Passing the API Key** (validated in constant time via `hmac.compare_digest`):
  - Header (recommended): `X-API-Key: tbx-default-api-key-2026`
  - Bearer header: `Authorization: Bearer tbx-default-api-key-2026`
  - Query parameter: `?api_key=tbx-default-api-key-2026`
- Missing or invalid keys receive `401 Unauthorized` JSON responses.

---

## Quick Start (Local HTTPS)

```bash
# Clone the repository
git clone https://github.com/similecat/toolbox.git
cd toolbox

# Install dependencies
pip install -r requirements.txt

# Start HTTPS server on port 5000 (auto-generates self-signed cert in instance/ssl/)
python run.py
```

Open `https://localhost:5000` in your browser (accept the self-signed certificate warning in the browser), click **Create Account** (`/register`), and register with an allow-listed email (default: `bo.yang@hotmail.com`).

---

## Production Deployment (Ubuntu / Linux with Nginx HTTPS + Gunicorn)

### Quick Setup Script

```bash
# Pull from prod branch, generate self-signed TLS cert, and configure Nginx HTTPS + Gunicorn
sudo bash setup_nginx.sh

# Or deploy directly from the local directory without pulling from GitHub
sudo bash setup_nginx.sh --local
```

The script will:
1. Sync application code to `/opt/toolbox` (preserving `instance/` and `data/`)
2. Install `nginx`, `openssl`, and Python dependencies
3. Create the `toolbox` systemd service running Gunicorn (`gevent` worker) on `/run/gunicorn/toolbox.sock`
4. Generate a self-signed TLS certificate at `/etc/nginx/ssl/toolbox.crt` (if not already present)
5. Configure Nginx to redirect port `80` → `443` and serve HTTPS on port `443`
6. Enable and start both `toolbox` and `nginx`

### Redeploying Updates

```bash
# Pull latest prod branch and restart Gunicorn (preserves users, allow-list, settings, and jobs in data/)
sudo bash redeploy.sh

# Or sync from local directory
sudo bash redeploy.sh --local
```

### Managing Services

| Command | Description |
|---|---|
| `sudo systemctl status toolbox` | Check Gunicorn service status |
| `sudo systemctl restart toolbox` | Restart Gunicorn |
| `sudo systemctl status nginx` | Check Nginx status |
| `journalctl -u toolbox` | View Gunicorn logs |
| `/var/log/nginx/` | Nginx access and error logs |

### Backing Up the Production Encrypted EPUB Vault to Local

Encrypted EPUB vaults live exclusively on the server under `/opt/toolbox/data/epub_vault` (never tracked in Git). Run `backup_prod_vault.py` locally to pull timestamped, checksum-verified backups into `backups/epub_vault/<YYYYMMDD_HHMMSS>/`:

```bash
# Create a new timestamped backup from production (auto-detects SSH key)
python backup_prod_vault.py

# Create a backup and retain only the 30 newest local versions
python backup_prod_vault.py --keep 30

# List all local timestamped backup versions
python backup_prod_vault.py --list
```
Each version directory (`backups/epub_vault/<YYYYMMDD_HHMMSS>/`) stores an extracted `vault/` copy, a compressed `epub_vault_<timestamp>.tar.gz` archive, and `backup_manifest.json` with per-file SHA-256 checksums.

---

## Running the TTS Worker

The TTS worker registers with Service Discovery (`service_type="tts"`), sends live heartbeats + synthesis telemetry, exposes direct Peer-to-Peer (`synthesize`, `list_voices`) RPC operations for peer workers, and polls `/api/tts/worker/jobs?status=pending` over HTTPS to process queued jobs.

```bash
cd VibeVoice
pip install -e .
cd demo

# Connect to local HTTPS server (auto-selects P2P port or specify --p2p_port)
python tts_worker.py --base_url https://localhost:5000 --p2p_port 9410

# Connect to remote HTTPS deployment
python tts_worker.py --base_url https://byang.japaneast.cloudapp.azure.com --api_key tbx-default-api-key-2026 --p2p_port 9410
```

### Worker Command-Line Options

| Option | Default | Description |
|---|---|---|
| `--base_url` | `https://localhost:5000` | Base HTTPS URL of the Toolbox server |
| `--api_key` | `TOOLBOX_API_KEY` or `tbx-default-api-key-2026` | Shared REST API key |
| `--verify_ssl` | `False` | Enable strict CA verification (off by default for self-signed certs) |
| `--worker_id` | Auto-generated | Stable worker instance ID in Service Discovery |
| `--worker_name` | Auto-generated | Friendly worker display name in `/services` |
| `--heartbeat_interval` | `30` | Service Discovery heartbeat interval in seconds |
| `--p2p_host` | `0.0.0.0` | Bind address for direct Peer-to-Peer worker RPC server |
| `--p2p_port` | `0` (ephemeral) | Listen port for direct P2P worker RPC server |
| `--p2p_advertise_host` | Auto-detected | Explicit routable IP/hostname advertised to peer workers |
| `--model_path` | Auto-detect | Path to VibeVoice model |
| `--device` | Auto-detect | Device for inference: `cuda`, `mps`, `cpu` |
| `--interval` | `5` | Polling interval in seconds |
| `--idle_timeout` | `60` | Seconds of idle time before unloading model from memory |
| `--cfg_scale` | `1.3` | CFG scale for generation |
| `--seed` | `None` | Random seed for reproducibility |
| `--no_relay` | Off | Disable the reverse-channel relay loop (NAT-relayed `synthesize`/`list_voices` RPC through the web server) |

---

## REST API Reference

Include `X-API-Key: <api_key>` (or `Authorization: Bearer <api_key>`) on all REST API requests. When using `curl` against a self-signed certificate, pass `-k` (`--insecure`).

### GitHub Repo Downloader API

**POST** or **GET** `/api/github/download`

Download a GitHub repository as a `.zip` archive.

```bash
curl -k -X POST https://byang.japaneast.cloudapp.azure.com/api/github/download \
  -H "X-API-Key: tbx-default-api-key-2026" \
  -H "Content-Type: application/json" \
  -d '{"github_url": "https://github.com/octocat/Hello-World"}' \
  -o Hello-World.zip
```

### Text-to-Voice APIs

#### Submit a Job
**POST** `/api/tts/submit`
```bash
curl -k -X POST https://byang.japaneast.cloudapp.azure.com/api/tts/submit \
  -H "X-API-Key: tbx-default-api-key-2026" \
  -H "Content-Type: application/json" \
  -d '{"text": "Hello, this is a test.", "language": "en"}'
```

#### List Jobs
**GET** `/api/tts/jobs?status=pending`
```bash
curl -k https://byang.japaneast.cloudapp.azure.com/api/tts/jobs \
  -H "X-API-Key: tbx-default-api-key-2026"
```

#### Get Job Details
**GET** `/api/tts/job/<job_id>`

#### Update Job Status
**POST** `/api/tts/job/<job_id>/status` — JSON body: `{"status": "processing", "error": null}`

#### Upload Audio Result
**POST** `/api/tts/job/<job_id>/result` — Multipart form data with `audio` file field (or `error` field).

#### Play or Download Completed Audio
- **Online Playback (Inline + HTTP `Range` `206` Streaming)**: **GET** `/tts/play/<job_id>` (Web UI) or `/api/tts/job/<job_id>/play` (REST API)
- **One-Click Download (`attachment`)**: **GET** `/api/tts/job/<job_id>/download` (or `/tts/download/<job_id>`)
```bash
curl -k -L https://byang.japaneast.cloudapp.azure.com/api/tts/job/<job_id>/download \
  -H "X-API-Key: tbx-default-api-key-2026" \
  -o output.wav
```

#### Retry / Delete a Job
- **POST** `/api/tts/job/<job_id>/retry`
- **DELETE** `/api/tts/job/<job_id>`

### Encrypted EPUB Reader APIs
- **GET** `/api/epub/vault/status` — Check whether the server-side encrypted vault (`data/epub_vault/`, preserved across redeployments and never stored in git) is initialized and unlocked.
- **POST** `/api/epub/vault/init` / `/api/epub/vault/unlock` / `/api/epub/vault/lock` — Initialize, unlock with master passphrase, or lock the in-memory vault key.
- **GET** `/api/epub/books` / **POST** `/api/epub/books/import` / **POST** `/api/epub/books/import-vault` — List encrypted books or import `.epub` / portable `.vault` archives.
- **GET** `/api/epub/books/<book_id>` / **DELETE** `/api/epub/books/<book_id>` — Load book metadata, TOC, spine, and study state, or zero-overwrite delete encrypted objects.
- **GET** `/api/epub/books/<book_id>/chapters/<spine_index>` & `/assets?path=...` — Serve sanitized chapter HTML/CSS and decrypted in-memory book assets.
- **PUT** `/progress`, **POST/PATCH/DELETE** `/bookmarks`, **POST/PATCH/DELETE** `/annotations`, **GET/POST** `/export/{epub,markdown,vault}` — Manage reading progress, study notes, and exports.

### Admin Allow-List API (Requires Admin Web Session)
- **GET** `/api/admin/allowlist` — List allow-listed emails and registration status
- **POST** `/api/admin/allowlist` — Add email (`{"email": "user@example.com"}`)
- **DELETE** `/api/admin/allowlist` — Remove email (`{"email": "user@example.com"}`)

### Chat APIs (`/chat` web UI & `/api/chat/*`)
- **GET** `/api/chat/models` — Live model list across healthy `llm-worker` peers (`capabilities.models`).
- **GET/POST** `/api/chat/sessions` — List or create chat sessions (`{"title", "model", "system_prompt"}`).
- **GET/DELETE** `/api/chat/sessions/<id>` — Session detail with message history, or delete.
- **POST** `/api/chat/sessions/<id>/messages` — `{"content", "model"?}`: stores the user message, relays an OpenAI chat-completions request to an `llm-worker` peer through the reverse-channel relay, and stores the assistant reply. Returns `503` when no healthy LLM worker is registered.

### Machine Discovery APIs & Cross-Platform Client Agent
- **GET** `/api/machines` — List all registered machines with `machine_name`, `ipv4`, `ipv6`, `public_ip`, `serving_status`, `health_status` (`healthy`, `unhealthy`, `unresponsive`, `offline`), and `effective_status`. Supports `?status=`, `?health=`, and `?q=` filters.
- **POST** `/api/machines/register` — Register or update full machine metadata and reset heartbeat timer.
- **POST** `/api/machines/heartbeat` — Ultra-lightweight `60s` pulse (`204 No Content`, or `205 Reset Content` if full registration is required).
- **POST** `/api/machines/deregister` — Mark a machine `stopped` / `offline` on graceful shutdown.
- **DELETE** `/api/machines/<machine_id>` — Remove a retired machine entry.
- **GET** `/api/machines/agent.py` (or `/machines/agent.py`) — Download the zero-dependency Python 3 client script (`clients/machine_agent.py`) for Linux & Windows:

```bash
# Run client agent on Linux or Windows
python3 clients/machine_agent.py --server https://byang.japaneast.cloudapp.azure.com --api-key <API_KEY>

# Install as background service (systemd on Linux, Scheduled Task on Windows)
sudo python3 clients/machine_agent.py --server https://byang.japaneast.cloudapp.azure.com --api-key <API_KEY> --install-service
```

### Worker Service Discovery & Direct P2P Mesh APIs (`/services` & `clients/worker_sdk.py`)
- **Mandatory Worker Policy**: All worker-only endpoints (`GET /api/tts/worker/jobs`, `POST /api/tts/job/<id>/status`, `POST /api/tts/job/<id>/result`, and any future `@require_registered_worker("<service_type>")` routes) require an active worker registration lease (`X-Worker-Id` + `X-Worker-Lease`), returning `428 Precondition Required` if unregistered or expired (`>1.5×` `heartbeat_interval`).
- **GET** `/api/services` — List fleet summary KPIs, grouped `service_catalog`, and all registered workers (supports `ETag` / `If-None-Match` `304 Not Modified`, `?service_type=`, `?status=`, `?health=`, `?capability=`, `?model=`, and `?q=`). Accessible to logged-in web users and API-key clients.
- **GET** `/api/services/discover/<service_type>` — Pull routable online peer workers and their ranked P2P endpoints (supports `ETag` caching, `?capability=key:val`, and `?model=<name-or-slug>` for LLM peers). For `llm-inference` peers, authenticated clients also receive `backend_api_key`.
- **GET** `/api/services/<worker_id>` — Fetch full worker basic info, live status, custom statistics, and 5-minute historical metric rollups (`?hours=24`).
- **POST** `/api/services/register` — Register worker service metadata, capabilities, and P2P endpoints; returns `worker_lease_token`, `peer_auth_token`, and `peer_verify_secret`.
- **POST** `/api/services/heartbeat` — Send `30s` live status & statistical telemetry pulse (`204 No Content` with refreshed `X-Peer-Token`, or `205 Reset Content` to trigger automatic re-registration).
- **POST** `/api/services/deregister` & **DELETE** `/api/services/<worker_id>` — Gracefully mark a worker offline or delete a retired worker record.
- **GET** `/api/services/worker_sdk.py` (or `/services/worker_sdk.py`) — Download the standalone zero-dependency Python 3.8+ SDK (`clients/worker_sdk.py`) for building workers that call peer workers directly (`runtime.call_peer("tts", "synthesize", ...)` / `runtime.call_peer_raw(...)`) with offline HMAC `X-Peer-Token` verification and automatic replica failover.

### Reverse-Channel RPC Relay (NAT Traversal Through the Web Server)

Backend machines behind NAT cannot be reached inbound, but their workers keep an **outbound-only** HTTPS connection to the web server for registration & heartbeats. The relay reuses that channel to deliver RPC calls in the reverse direction:

```text
Caller (anywhere)                     Web Server (Flask)                     Worker (behind NAT)
POST /peer/v1/proxy/... ────────────► RelayRouter queues per worker    ◄─── GET /api/services/relay/poll (long-poll)
                                       blocks caller on Future         ───► batch of relay requests delivered
                                       ◄─── POST /api/services/relay/result ── worker executes op locally & posts result
◄── relayed response ─────────────────┘
```

- **Caller routes** (shared API key, logged-in session, or registered worker headers):
  - `POST /peer/v1/proxy/worker/<worker_id>/<operation>?timeout=<sec>` — relay to one specific worker.
  - `POST /peer/v1/proxy/service/<service_type>/<operation>?timeout=<sec>` — relay to the best-ranked healthy peer of a service type (e.g. `llm-worker`).
  - Request body is passed verbatim (base64-safe, up to 32 MiB); the worker's status code, content type, and body are returned as-is with `X-Relay-Worker-Id` / `X-Relay-Transport: relay` headers.
- **Worker routes** (require `X-Worker-Id` + `X-Worker-Lease`):
  - `GET /api/services/relay/poll?wait_sec=25` — long-poll for queued requests (base64 envelopes with `request_id`, `operation`, `body_b64`, `timeout_ms`, caller identity).
  - `POST /api/services/relay/result` — `{"results": [{"request_id", "status_code", "content_type", "headers", "body_b64"}]}`.
  - `GET /api/services/relay/stats` (admin) — live queue depth per worker.
- **Deadline discipline**: requests carry a deadline; the router drops expired requests before delivery and a background sweeper resolves abandoned caller futures with `504 relay_timeout`. Workers advertise `capabilities.transport = ["p2p", "relay"]` when the relay loop is enabled (`enable_relay=True` in `ToolboxWorkerRuntime`, on by default for `clients/llm_worker.py`; `--no-relay` disables it).
- **Server-side client**: `relay/client.py::RelayClient` (registered as `app.extensions["relay_client"]`) is used by server-hosted tools — the EPUB quiz service prefers it for LLM calls (`TOOLBOX_QUIZ_LLM_MODEL` / `TOOLBOX_LLM_MODEL` pin the model), and the Chat tool answers every message through it.
- **Production notes**: `setup_nginx.sh` disables buffering and raises timeouts for `/api/services/relay/` and `/peer/v1/proxy/` (gunicorn `--timeout 900`). Each held long-poll occupies one gevent worker slot; keep worker counts modest or raise `--workers`.

### LLM Service Categories (`clients/llm_worker.py`)

A single LLM worker process registers **two** service categories on the fleet, bridging any locally-running OpenAI-compatible inference server (e.g. the Qwen4-35B-A3B deployment served by Basalt):

- **`llm-worker` (P2P proxy)** — the Toolbox mesh worker. Must declare `capabilities.models[]` (`{name, slug, size, quantization, context_length, api_style, ...}`) at registration and heartbeat; the server rejects payloads without models. Models are probed live from `{inference_url}/v1/models` at startup and every `--model-refresh-sec` (default 300s), so hot-swapped models update without a restart. P2P operations: `list_models`, `proxy_chat` (raw OpenAI `/v1/chat/completions` passthrough incl. streaming bodies), and `proxy_raw` (arbitrary path passthrough). The reverse-channel **relay loop is enabled by default** (`--no-relay` disables it): the worker long-polls `/api/services/relay/poll` so NAT-bound machines still receive `proxy_chat`/`proxy_raw` RPC calls through the web server, and advertises `capabilities.transport = ["p2p", "relay"]`.
- **`llm-inference` (direct Basalt)** — direct registration of the inference backend itself: exposes the backend's **own port** (no P2P server) with `loopback` / `lan_ipv4` / `ipv6` / `public` scoped endpoints (`api_prefix=/v1`), carries live `/health` status in `capabilities.backend_health`, and stores the backend API key in `capabilities.backend_api_key`. **Every authenticated Toolbox client (logged-in web user or shared API key) can read the backend key** from `/api/services`, `/api/services/discover/llm-inference`, and `/api/services/<worker_id>` responses (top-level `backend_api_key` field); the Worker & Service Discovery page shows a click-to-copy 🔑 chip.
- **Discovery by model**: `GET /api/services?service_type=llm-worker&model=Qwen4-35B-A3B`, `GET /api/services/discover/llm-worker?model=qwen4-35b-a3b`, or capability syntax `?capability=model:qwen4-35b-a3b`.
- **Boot-time auto-start**: `--install-service` registers a systemd unit (`toolbox-llm-worker.service`) on Linux or a `/SC ONSTART` Scheduled Task (`ToolboxLLMWorker`, with API keys stored in `worker.env` instead of the task command line) on Windows — both start with the machine, with no logon required.

```bash
# Foreground
python clients/llm_worker.py --server https://byang.japaneast.cloudapp.azure.com \
    --api-key <API_KEY> --inference-url http://127.0.0.1:8080 \
    --inference-api-key <BASALT_API_KEY>

# Boot-time auto-start (Linux sudo / Windows with account password)
sudo python clients/llm_worker.py --server ... --api-key <API_KEY> --install-service
python clients/llm_worker.py --server ... --api-key <API_KEY> --service-password <PW> --install-service
```

> Worker P2P endpoints are advertised with all reachable scopes: `lan_ipv4`, `loopback`, `ipv6` (global source address probing), and `public` (egress IP, only when it differs from the LAN IP, i.e. NAT/port-forwarding exists).

---

## Fleet Deployment & Service Management (`fleet_deploy.py` + `fleet.json`)

All machines and the services running on them are declared in **`fleet.json`** (committed). The orchestrator **`fleet_deploy.py`** reads fleet definitions from `fleet.json` and credentials (SSH users/passwords, sudo passwords, API keys) from the git-ignored `secrets.json` via `secrets_manager.py`.

> **⚠️ MANDATORY MAINTENANCE RULE:** **Every time you add a new service or a new machine to the fleet, you MUST update `fleet.json` (and add the machine's SSH/sudo credentials to `secrets.json`) so `fleet_deploy.py` keeps managing the complete fleet correctly.** An unregistered machine/service is invisible to `status`, `stop`, `upgrade`, and `start` operations.

### Current fleet (as detected & registered)

| Machine | OS | Services | Manager |
|---|---|---|---|
| `byang.japaneast.cloudapp.azure.com` (jasondev, prod) | Ubuntu | `toolbox` (Gunicorn+nginx HTTPS app) | systemd `toolbox` |
| | | `auto-restart` (daily 2AM prod-branch puller) | none (passive daemon) |
| `192.168.0.116` (yangbodeMacBook-Pro) | macOS | `machine-agent` (Machine Discovery agent) | launchd `com.toolbox.machine-agent` (LaunchDaemon, root) |
| `192.168.0.132` (nick) | Ubuntu 24.04 | `basalt` (Qwen4-35B-A3B inference on 127.0.0.1:8080) | systemd `basalt` |
| | | `toolbox-llm-worker` (LLM worker P2P + direct Basalt registration) | systemd `toolbox-llm-worker` |
| | | `machine-agent` (Machine Discovery agent, checks tcp:8080) | systemd `toolbox-machine-agent` |

### Commands

```bash
pip install paramiko        # one-time requirement for fleet_deploy.py

python fleet_deploy.py status                          # live status of every service on every machine
python fleet_deploy.py status --machine 192.168.0.132 # filter to one machine
python fleet_deploy.py stop  --service basalt          # stop one service (sudo via secrets.json)
python fleet_deploy.py start --service basalt          # start one service
python fleet_deploy.py restart --machine 192.168.0.116 # restart everything on one machine
python fleet_deploy.py upgrade                         # upgrade all script-upgradable services fleet-wide
python fleet_deploy.py all stop                        # stop the entire fleet
python fleet_deploy.py all upgrade                     # upgrade the entire fleet
python fleet_deploy.py all start                       # start the entire fleet
```

Exit code is non-zero if any operation failed, so it is CI/cron friendly.

### How upgrades work per service type

- **`upgrade.type = "script"`** (systemd/launchd worker services): `fleet_deploy.py` uploads the listed local script file(s) (e.g. `clients/machine_agent.py`, `clients/llm_worker.py` + `clients/worker_sdk.py`) into the service's `worker_dir`/`agent_dir` via SFTP + `sudo install`, then restarts the unit/daemon and verifies it came back active/running.
- **`upgrade.type = "bash"`**: uploads the script (+ any `include` files) to the remote machine and runs it with sudo. **Safety rule:** a `bash` upgrade with `--local` args is refused unless an `include` list is provided, because `redeploy.sh --local` rsyncs `--delete` from the script's own directory and would wipe a remote app dir it was not run from.
- **`upgrade.type = "none"`**: manual process, described in the service's `upgrade.description`. Examples:
  - **prod `toolbox` app**: code flows through Git — push to the `prod` branch, then on the server run `sudo bash /opt/toolbox/redeploy.sh` (git mode). `auto_restart` also pulls `prod` daily at 2:00 AM.
  - **`basalt`**: versioned install under `/home/simon/basalt-v<ver>-linux-x64`; upgrade by installing a new version, editing `/etc/systemd/system/basalt.service`, then `sudo systemctl daemon-reload`.

### Adding a new machine or service — checklist

1. Add SSH (and sudo) credentials for the machine to `secrets.json` under `servers` (git-ignored; see `secrets.example.json` for shape).
2. Add the machine (or a new `services[]` entry on an existing machine) to `fleet.json` with: `name`, `description`, `manager` (`systemd` | `launchd` | `none`), the unit/label/plist identifiers, and an `upgrade` block (`type`, `script`, `worker_dir`/`agent_dir`, `worker_files`).
3. Verify with `python fleet_deploy.py status --machine <host>` that the new entry is detected, then exercise `stop`/`start` on it once.
4. Commit the `fleet.json` change (and the updated `secrets.example.json` shape if the schema grew). **Never commit `secrets.json`.**

---

## Auto-Restart Monitor

The `auto_restart.py` daemon monitors the standalone app and pulls updates daily at 2:00 AM from `prod`:

```bash
python auto_restart.py
```

## Running Tests

```bash
python -m unittest discover -s tests -p "test_*.py" -v
```
