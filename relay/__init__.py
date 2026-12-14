"""Reverse-channel RPC package: relay worker requests through the public web server.

Workers behind NAT keep an outbound-only connection to the web server. The relay
router queues caller requests per worker; workers long-poll for work and POST
results back over the same channel.
"""
from .relay_router import (
    DEFAULT_MAX_BODY_BYTES,
    DEFAULT_MAX_QUEUED_PER_WORKER,
    DEFAULT_POLL_WAIT_SEC,
    RelayError,
    RelayRequest,
    RelayResponse,
    RelayRouter,
)
from .blueprint import create_relay_blueprint
from .client import RelayClient, RelayClientError

__all__ = [
    "DEFAULT_MAX_BODY_BYTES",
    "DEFAULT_MAX_QUEUED_PER_WORKER",
    "DEFAULT_POLL_WAIT_SEC",
    "RelayClient",
    "RelayClientError",
    "RelayError",
    "RelayRequest",
    "RelayResponse",
    "RelayRouter",
    "create_relay_blueprint",
]