#!/usr/bin/env python3
"""Minimal term-llm proxy adapter for official google-colab-cli (0.7.4 / 0.8.1).

Injects a narrow allowlisted control-only requests.Session into colab_cli so
only /tun/m/{ccu-info,assignments,assign,unassign/<endpoint>} are routed
through the scoped term-llm proxy mount. Dynamic runtimes stay direct.
"""

from __future__ import annotations

import logging
import os
import re
import sys
from typing import Any, Optional
from urllib.parse import parse_qsl, urlsplit

import requests

COLAB_HOST = "colab.research.google.com"
_ENDPOINT_RE = re.compile(r"^[A-Za-z0-9._-]+$")
_DENIED_QUERY = frozenset({"access_token", "api_key", "authorization"})


class AdapterError(RuntimeError):
    pass


def _allowed_control_path(method: str, path: str) -> bool:
    if not path or any(s in path for s in ("\\", "%", "//", "..")):
        return False
    if any(ord(ch) < 32 or ord(ch) == 127 for ch in path):
        return False
    if method == "GET" and path in ("/tun/m/ccu-info", "/tun/m/assignments", "/tun/m/assign"):
        return True
    if method == "POST" and path == "/tun/m/assign":
        return True
    if method in ("GET", "POST") and path.startswith("/tun/m/unassign/"):
        ep = path[len("/tun/m/unassign/") :]
        return bool(ep) and "/" not in ep and bool(_ENDPOINT_RE.match(ep))
    return False


def _check_query(raw_query: str, params: Any) -> None:
    keys = [k for k, _ in parse_qsl(raw_query, keep_blank_values=True)]
    if isinstance(params, dict):
        keys.extend(str(k) for k in params.keys())
    elif isinstance(params, (list, tuple)):
        keys.extend(str(item[0]) for item in params if isinstance(item, (list, tuple)) and item)
    for k in keys:
        if k.lower().replace("-", "_") in _DENIED_QUERY:
            raise AdapterError(f"query parameter {k!r} is not permitted on proxied Colab control requests")


class ControlSession(requests.Session):
    """Forwards only allowlisted Colab control requests to the pinned proxy mount."""

    def __init__(self, proxy_url: str, token: str):
        super().__init__()
        self.trust_env = False
        self._proxy_url = proxy_url.rstrip("/")
        self._token = token

    def request(self, method: str, url: str, *args: Any, **kwargs: Any) -> requests.Response:
        m = (method or "").upper()
        parsed = urlsplit(str(url))
        host = (parsed.hostname or "").lower()
        if (
            parsed.scheme != "https"
            or host != COLAB_HOST
            or (parsed.port not in (None, 443))
            or parsed.username is not None
            or parsed.password is not None
            or parsed.fragment
        ):
            raise AdapterError(f"blocked non-control Colab request to {parsed.scheme}://{parsed.netloc}")
        if not _allowed_control_path(m, parsed.path):
            raise AdapterError(f"blocked disallowed Colab control endpoint: {m} {parsed.path}")
        _check_query(parsed.query, kwargs.get("params"))
        rewritten = f"{self._proxy_url}{parsed.path}"
        if parsed.query:
            rewritten = f"{rewritten}?{parsed.query}"
        kwargs["allow_redirects"] = False
        if kwargs.get("headers"):
            kwargs["headers"] = {
                k: v for k, v in dict(kwargs["headers"]).items() if k.lower() != "authorization"
            }
        return super().request(m, rewritten, *args, **kwargs)

    def send(self, request: requests.PreparedRequest, **kwargs: Any) -> requests.Response:
        if not (request.url or "").startswith(self._proxy_url + "/tun/m/"):
            raise AdapterError("blocked request outside pinned Colab proxy mount")
        kwargs["allow_redirects"] = False
        for k in list(request.headers.keys()):
            if k.lower() == "authorization":
                del request.headers[k]
        request.headers["Authorization"] = f"Bearer {self._token}"
        resp: Optional[requests.Response] = None
        try:
            resp = super().send(request, **kwargs)
        finally:
            request.headers["Authorization"] = "[redacted]"
            if resp is not None and resp.request is not None:
                resp.request.headers["Authorization"] = "[redacted]"
        if resp.is_redirect or (300 <= resp.status_code < 400):
            code = resp.status_code
            resp.close()
            raise AdapterError(f"proxied Colab control request received redirect (HTTP {code}); redirects are disabled")
        return resp


def no_login(*args, **kwargs):
    raise AdapterError("direct Google authentication is disabled")


def prepare_cli(control):
    # Patch before importing the commands: automation imports get_credentials
    # by value. A private HOME alone doesn't isolate the 0.8.1 OS keyring.
    os.environ["PYTHON_KEYRING_BACKEND"] = "keyring.backends.null.Keyring"
    from colab_cli import auth
    auth.get_credentials = no_login
    auth._get_google_auth_credentials = auth._get_adc_credentials = no_login

    from colab_cli import cli, common
    from colab_cli.client import Client, Prod
    from colab_cli.commands import automation

    common.get_credentials = automation.get_credentials = no_login
    common.state._client = Client(Prod(), control)
    cli.setup_logging = lambda *_: None
    cli.auto_update.run_background_check = lambda: None
    return cli


def main():
    from importlib.metadata import version
    from pathlib import Path

    # Fail closed if the CLI changes where or how it obtains credentials.
    if version("google-colab-cli") not in {"0.7.4", "0.8.1"}:
        raise AdapterError("install google-colab-cli 0.7.4 or 0.8.1 for proxy support")
    token_file = Path(os.environ.pop("TERM_LLM_COLAB_PROXY_TOKEN_FILE"))
    token = token_file.read_text(encoding="utf-8").strip()
    token_file.unlink()
    control = ControlSession(os.environ.pop("TERM_LLM_COLAB_PROXY_URL"), token)

    # 0.7.4 logs complete request headers and runtime tokens at DEBUG.
    logging.disable(logging.CRITICAL)
    (Path.home() / ".config" / "colab-cli").mkdir(mode=0o700, parents=True, exist_ok=True)
    cli = prepare_cli(control)
    from colab_cli.client import ColabRequestError

    sys.argv = ["colab", *sys.argv[2:]]
    try:
        cli.main()
    except AdapterError:
        raise
    except ColabRequestError as exc:
        status = exc.response.status_code
        hint = "; check the proxy token and client approval" if status in (401, 403) else ""
        raise AdapterError(f"Colab control request failed (HTTP {status}){hint}") from None
    except Exception as exc:
        # Do not dump response bodies or traceback locals on control errors.
        raise AdapterError(f"Colab request failed ({type(exc).__name__})") from None


if __name__ == "__main__":
    try:
        main()
    except AdapterError as exc:
        sys.exit(str(exc))
