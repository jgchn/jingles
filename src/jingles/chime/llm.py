"""LiteLLM client for summaries and digest text (owner: chime). DESIGN.md 3.4.

Uses the proxy's Anthropic-format POST {llm.base_url}/v1/messages with
`Authorization: Bearer $LITELLM_KEY` (as ANTHROPIC_AUTH_TOKEN would); the model is
cfg.model_for(role).
"""

import httpx

from jingles.config import Config, Role

ANTHROPIC_VERSION = "2023-06-01"
TIMEOUT_S = 60.0


class LLMError(Exception):
    """Transport failure, non-2xx, or an empty completion. Callers alert AlertKind.LITELLM."""


class LLMClient:
    def __init__(self, cfg: Config, api_key: str, *, http: httpx.Client | None = None) -> None:
        self.cfg = cfg
        self._url = cfg.llm.base_url.rstrip("/") + "/v1/messages"
        self._headers = {
            "Authorization": f"Bearer {api_key}",
            "anthropic-version": ANTHROPIC_VERSION,
        }
        self._http = http or httpx.Client(timeout=TIMEOUT_S)

    def complete(
        self, role: Role, prompt: str, *, system: str | None = None, max_tokens: int = 300
    ) -> str:
        """Return the completion text, stripped."""
        body: dict = {
            "model": self.cfg.model_for(role),
            "max_tokens": max_tokens,
            "messages": [{"role": "user", "content": prompt}],
            # Short, simple outputs: low effort keeps thinking from eating max_tokens.
            "output_config": {"effort": "low"},
        }
        if system:
            body["system"] = system
        try:
            resp = self._http.post(self._url, json=body, headers=self._headers)
        except httpx.HTTPError as e:
            raise LLMError(f"LiteLLM request failed: {e}") from e
        if not resp.is_success:
            raise LLMError(f"LiteLLM returned {resp.status_code}: {resp.text[:200]}")
        try:
            blocks = resp.json().get("content") or []
        except ValueError as e:
            raise LLMError("LiteLLM returned invalid JSON") from e
        text = "".join(b.get("text", "") for b in blocks if b.get("type") == "text").strip()
        if not text:
            raise LLMError("LiteLLM returned an empty completion")
        return text

    def close(self) -> None:
        self._http.close()
