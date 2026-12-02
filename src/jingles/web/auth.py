"""Identity from the OAuth proxy headers, and stateless CSRF tokens bound to that identity."""

import hashlib
import hmac
import secrets

from starlette.requests import Request


def identity(request: Request, header: str, allowed: list[str]) -> str | None:
    """The proxy-supplied identity in header if it is in allowed (case-insensitive), else None.

    The OpenShift OAuth proxy sets header and strips any client-supplied copy.
    """
    value = request.headers.get(header, "").strip()
    if value and value.casefold() in {a.strip().casefold() for a in allowed}:
        return value
    return None


class Csrf:
    """HMAC(secret, user) tokens: no session store needed, and a token can't be replayed by
    another user. The secret is per process, so a restart invalidates open forms."""

    def __init__(self, secret: bytes | None = None) -> None:
        self._secret = secret or secrets.token_bytes(32)

    def token(self, user: str) -> str:
        return hmac.new(self._secret, user.casefold().encode(), hashlib.sha256).hexdigest()

    def check(self, user: str, token: str) -> bool:
        return hmac.compare_digest(self.token(user), token)
