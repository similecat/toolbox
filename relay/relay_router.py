"""In-memory reverse-channel RPC router.

Callers submit RPC requests targeting a worker behind NAT. The web server keeps
each request in a per-worker FIFO queue; the worker long-polls
GET /api/services/relay/poll, executes the operation locally, and posts the
result back to POST /api/services/relay/result. Callers block on a Future that
is resolved by the result postback or by the deadline sweeper (504).
"""
from __future__ import annotations

import threading
import time
from concurrent.futures import Future
from dataclasses import dataclass, field
from typing import Any, Callable, Dict, List, Optional, Tuple

DEFAULT_MAX_QUEUED_PER_WORKER = 128
DEFAULT_MAX_BODY_BYTES = 32 * 1024 * 1024  # 32 MiB per relay request body
DEFAULT_POLL_WAIT_SEC = 25.0
DEFAULT_MAX_TIMEOUT_SEC = 900.0
DEFAULT_SWEEP_INTERVAL_SEC = 5.0
# Long generations (large max_tokens, slow backends) can legitimately exceed
# the chat default; callers may raise the per-call ceiling up to this bound.
MAX_RELAY_TIMEOUT_SEC = 900.0
GATEWAY_TIMEOUT_BODY = b'{"error":"Relay request timed out waiting for the worker to respond","code":"relay_timeout"}'


class RelayError(Exception):
    """Raised when a relay call cannot be completed by the web server itself."""

    def __init__(self, message: str, *, status_code: int = 502, code: str = "relay_error") -> None:
        super().__init__(message)
        self.status_code = status_code
        self.code = code


@dataclass
class RelayRequest:
    request_id: str
    worker_id: str
    operation: str
    body: bytes
    headers: Dict[str, str]
    caller_worker_id: str = ""
    caller_service_type: str = ""
    deadline: float = 0.0
    timeout_sec: float = 0.0
    future: "Future[RelayResponse]" = field(default_factory=Future)


@dataclass
class RelayResponse:
    status_code: int
    content_type: str = "application/json"
    headers: Dict[str, str] = field(default_factory=dict)
    body: bytes = b""


class RelayRouter:
    """Thread-safe per-worker RPC queue with deadline enforcement."""

    def __init__(
        self,
        *,
        max_queued_per_worker: int = DEFAULT_MAX_QUEUED_PER_WORKER,
        max_body_bytes: int = DEFAULT_MAX_BODY_BYTES,
        max_timeout_sec: float = DEFAULT_MAX_TIMEOUT_SEC,
        clock: Optional[Callable[[], float]] = None,
        start_sweeper: bool = False,
        sweep_interval_sec: float = DEFAULT_SWEEP_INTERVAL_SEC,
    ) -> None:
        self.max_queued_per_worker = max(1, int(max_queued_per_worker))
        self.max_body_bytes = max(1, int(max_body_bytes))
        self.max_timeout_sec = max(1.0, float(max_timeout_sec))
        self._clock = clock or time.time
        self._lock = threading.Lock()
        self._cond = threading.Condition(self._lock)
        self._queues: Dict[str, List[RelayRequest]] = {}
        self._pending: Dict[str, RelayRequest] = {}
        self._poller_waiters: Dict[str, int] = {}
        self._poll_seq = 0
        self._sweep_interval_sec = max(0.5, float(sweep_interval_sec))
        self._sweep_stop = threading.Event()
        self._sweep_thread: Optional[threading.Thread] = None
        if start_sweeper:
            self.start_sweeper()

    # ------------------------------------------------------------
    # Lifecycle
    # ------------------------------------------------------------

    def start_sweeper(self) -> None:
        if self._sweep_thread is not None and self._sweep_thread.is_alive():
            return
        self._sweep_stop.clear()

        def _loop() -> None:
            while not self._sweep_stop.wait(timeout=self._sweep_interval_sec):
                try:
                    self.reap_expired()
                except Exception:
                    pass

        t = threading.Thread(target=_loop, name="toolbox-relay-sweeper", daemon=True)
        t.start()
        self._sweep_thread = t

    def stop_sweeper(self) -> None:
        self._sweep_stop.set()
        if self._sweep_thread is not None:
            self._sweep_thread.join(timeout=2.0)
            self._sweep_thread = None

    # ------------------------------------------------------------
    # Caller side
    # ------------------------------------------------------------

    def submit(
        self,
        worker_id: str,
        operation: str,
        body: bytes,
        headers: Optional[Dict[str, str]] = None,
        *,
        timeout_sec: float = 30.0,
        caller_worker_id: str = "",
        caller_service_type: str = "",
    ) -> RelayRequest:
        """Queue a relay request for `worker_id`; resolve it via complete() or deadline."""
        import uuid

        wid = str(worker_id or "").strip()
        op = str(operation or "").strip()
        if not wid or not op:
            raise RelayError("worker_id and operation are required", status_code=400)
        if len(body) > self.max_body_bytes:
            raise RelayError(
                f"Relay request body exceeds {self.max_body_bytes} bytes", status_code=413
            )
        timeout_sec = max(1.0, min(self.max_timeout_sec, float(timeout_sec)))

        req = RelayRequest(
            request_id=str(uuid.uuid4()),
            worker_id=wid,
            operation=op,
            body=bytes(body),
            headers=dict(headers or {}),
            caller_worker_id=str(caller_worker_id or ""),
            caller_service_type=str(caller_service_type or ""),
            deadline=self._clock() + timeout_sec,
            timeout_sec=timeout_sec,
        )

        with self._cond:
            queue = self._queues.setdefault(wid, [])
            if len(queue) >= self.max_queued_per_worker:
                raise RelayError(
                    f"Relay queue for worker '{wid}' is full "
                    f"({self.max_queued_per_worker} pending requests)",
                    status_code=503,
                )
            queue.append(req)
            self._pending[req.request_id] = req
            self._cond.notify_all()
        return req

    def await_response(self, req: RelayRequest, *, timeout: float = 0.0) -> RelayResponse:
        """Block the calling thread until the worker result arrives (or the deadline passes).

        `timeout <= 0` waits until the request deadline plus a 5s postback
        margin; a positive `timeout` overrides the wait budget (callers with
        their own deadline accounting should pass timeout_sec + margin).
        """
        remaining = req.deadline - self._clock() if timeout <= 0.0 else timeout
        try:
            return req.future.result(timeout=max(0.05, remaining + 5.0))
        except TimeoutError as exc:
            self._cancel(req)
            raise RelayError(
                "Relay response timed out", status_code=504, code="relay_timeout"
            ) from exc
        except RelayError:
            raise
        except Exception as exc:  # Future cancelled or broken
            raise RelayError(
                f"Relay call failed: {type(exc).__name__}: {exc}",
                status_code=502,
            ) from exc

    # ------------------------------------------------------------
    # Worker side
    # ------------------------------------------------------------

    def poll(self, worker_id: str, *, wait_sec: float = DEFAULT_POLL_WAIT_SEC) -> List[RelayRequest]:
        """Long-poll queued requests for `worker_id`; returns [] on timeout/idle."""
        wid = str(worker_id or "").strip()
        if not wid:
            raise RelayError("worker_id is required", status_code=400)
        wait_sec = max(0.0, min(60.0, float(wait_sec)))

        with self._cond:
            seq = self._poll_seq
            self._poll_seq += 1
            self._poller_waiters[wid] = seq
            deadline = time.monotonic() + wait_sec
            while True:
                queue = self._queues.get(wid)
                if queue:
                    # Drop expired requests before delivery; wake the callers.
                    now = self._clock()
                    fresh: List[RelayRequest] = []
                    expired: List[RelayRequest] = []
                    for req in queue:
                        (fresh if req.deadline > now else expired).append(req)
                    for req in expired:
                        self._remove_locked(req)
                        self._resolve_locked(req, 504, GATEWAY_TIMEOUT_BODY, code="relay_timeout")
                    if fresh:
                        batch = fresh[:32]
                        self._queues[wid] = queue[len(batch):]
                        return batch
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    self._poller_waiters.pop(wid, None)
                    return []
                self._cond.wait(timeout=min(remaining, 1.0))

    def complete(
        self,
        request_id: str,
        status_code: int,
        body: bytes,
        *,
        content_type: str = "application/json",
        headers: Optional[Dict[str, str]] = None,
    ) -> bool:
        """Resolve a relay request with the worker's response; False when unknown/expired."""
        rid = str(request_id or "").strip()
        with self._cond:
            req = self._pending.get(rid)
            if req is None:
                return False
            self._remove_locked(req)
            self._resolve_locked(req, int(status_code), bytes(body), content_type=content_type, headers=headers)
            return True

    def _cancel(self, req: RelayRequest) -> None:
        with self._cond:
            self._remove_locked(req)
            if not req.future.done():
                req.future.set_exception(
                    RelayError("Relay call cancelled", status_code=504, code="relay_timeout")
                )

    def _remove_locked(self, req: RelayRequest) -> None:
        self._pending.pop(req.request_id, None)
        queue = self._queues.get(req.worker_id)
        if queue and req in queue:
            queue.remove(req)
        if not queue:
            self._queues.pop(req.worker_id, None)

    def _resolve_locked(
        self,
        req: RelayRequest,
        status_code: int,
        body: bytes,
        *,
        content_type: str = "application/json",
        headers: Optional[Dict[str, str]] = None,
        code: Optional[str] = None,
    ) -> None:
        if req.future.done():
            return
        if code:
            req.future.set_exception(
                RelayError(
                    f"Relay call to worker '{req.worker_id}' timed out",
                    status_code=status_code,
                    code=code,
                )
            )
        else:
            req.future.set_result(
                RelayResponse(
                    status_code=status_code,
                    content_type=content_type,
                    headers=dict(headers or {}),
                    body=body,
                )
            )

    # ------------------------------------------------------------
    # Maintenance & introspection
    # ------------------------------------------------------------

    def reap_expired(self) -> int:
        """Resolve all expired pending requests with 504; returns the number reaped."""
        now = self._clock()
        reaped = 0
        with self._cond:
            for req in list(self._pending.values()):
                if req.deadline <= now:
                    self._remove_locked(req)
                    self._resolve_locked(req, 504, GATEWAY_TIMEOUT_BODY, code="relay_timeout")
                    reaped += 1
            # Drop queues that only contained expired items.
            for wid in list(self._queues.keys()):
                if not self._queues[wid]:
                    self._queues.pop(wid, None)
            if reaped:
                self._cond.notify_all()
        return reaped

    def queue_stats(self) -> Dict[str, Any]:
        now = self._clock()
        with self._lock:
            per_worker = {
                wid: [
                    {
                        "request_id": req.request_id,
                        "operation": req.operation,
                        "bytes": len(req.body),
                        "remaining_sec": round(max(0.0, req.deadline - now), 1),
                        "caller_worker_id": req.caller_worker_id,
                    }
                    for req in queue
                ]
                for wid, queue in self._queues.items()
            }
            total_queued = sum(len(q) for q in self._queues.values())
            total_bytes = sum(len(req.body) for q in self._queues.values() for req in q)
        return {
            "workers_with_pending_relay_requests": len(per_worker),
            "total_queued_requests": total_queued,
            "total_queued_bytes": total_bytes,
            "max_queued_per_worker": self.max_queued_per_worker,
            "max_body_bytes": self.max_body_bytes,
            "max_timeout_sec": self.max_timeout_sec,
            "workers": per_worker,
        }