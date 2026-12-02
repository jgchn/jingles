"""Slack app over Socket Mode (owner: chime), via slack_bolt. Outbound only.

Registers the `/pr` command and `message.im` events, both routed to
commands.handle_command. Replies are ephemeral in channels and DMs otherwise.

App mode only (cfg.slack.mode == "app"); ChimeApp is that mode's Sender. Every bot
message goes to cfg.slack.dm_user: slash replies are ephemeral (only the caller sees
them), and DMs from anyone else are ignored rather than answered.
"""

import logging
import threading
from collections.abc import Callable
from datetime import datetime
from pathlib import Path
from typing import Any

from slack_bolt import App
from slack_bolt.adapter.socket_mode import SocketModeHandler

from jingles import db
from jingles.chime.commands import handle_command
from jingles.chime.digest import deliver_digest
from jingles.chime.llm import LLMClient
from jingles.config import Config
from jingles.types import AlertFn, utcnow

log = logging.getLogger(__name__)

CONNECT_BACKOFF_S = (5.0, 300.0)  # first and longest wait between Socket Mode connect attempts


class ChimeApp:
    rich = True  # Sender: Block Kit and <url|label> links

    def __init__(
        self,
        cfg: Config,
        db_path: Path,
        bot_token: str,
        app_token: str,
        llm: LLMClient,
        alert: AlertFn | None = None,
    ) -> None:
        self.cfg = cfg
        self._db_path = db_path
        self._llm = llm
        self._alert = alert
        self._app_token = app_token
        # No auth.test at construction: keeps startup and tests off the network.
        self._app = App(token=bot_token, token_verification_enabled=False)
        self._client = self._app.client
        self._handler: SocketModeHandler | None = None
        self._stop = threading.Event()
        self._connector: threading.Thread | None = None
        # Tests replace these to connect without Slack.
        self._new_handler: Callable[[], SocketModeHandler] = lambda: SocketModeHandler(
            self._app, self._app_token
        )
        self._wait = self._stop.wait
        # bolt injects listener args by name and skips `self` on bound methods.
        self._app.command("/pr")(self._on_command)
        self._app.event("message")(self._on_message)

    def send(self, text: str, blocks: list[dict] | None = None) -> None:
        """chat.postMessage to cfg.slack.dm_user. Raises on Slack API errors."""
        # Posting to a user ID lands in that user's DM with the app.
        self._client.chat_postMessage(channel=self.cfg.slack.dm_user, text=text, blocks=blocks)

    def send_digest(self, now: datetime, *, scheduled: bool) -> None:
        """Build and DM the digest; the Scheduler fires it with scheduled=True."""
        deliver_digest(
            self._db_path, self.cfg, self._llm, self, now, scheduled=scheduled, alert=self._alert
        )

    def start(self) -> None:
        """Connect Socket Mode in a background thread; returns immediately. A failed
        connect is retried with exponential backoff until it succeeds or stop() is called,
        so a Slack outage at startup doesn't take the controller down. Once connected,
        the Socket Mode client reconnects on its own."""
        self._connector = threading.Thread(target=self._connect, name="chime-connect", daemon=True)
        self._connector.start()

    def stop(self) -> None:
        self._stop.set()
        if self._connector:
            self._connector.join(timeout=10)
        if self._handler:
            self._handler.close()
            self._handler = None

    def _connect(self) -> None:
        delay, longest = CONNECT_BACKOFF_S
        while not self._stop.is_set():
            handler = self._new_handler()
            try:
                handler.connect()
            except Exception as e:
                log.warning("Slack connect failed, retrying in %.0fs: %s", delay, e)
                if self._wait(delay):
                    return
                delay = min(delay * 2, longest)
                continue
            self._handler = handler
            log.info("Slack connected")
            return

    # --- listeners -----------------------------------------------------------------

    def _on_command(self, ack: Any, command: dict, respond: Any) -> None:
        ack()  # Slack needs the ack within 3s; a digest can take longer
        reply = self._reply(command.get("user_id", ""), command.get("text", ""))
        respond(text=reply, response_type="ephemeral")

    def _on_message(self, event: dict) -> None:
        if event.get("channel_type") != "im" or event.get("subtype") or event.get("bot_id"):
            return  # edits, joins, and our own messages
        user = event.get("user", "")
        if user != self.cfg.slack.dm_user:
            log.info("ignoring DM from %s", user)
            return
        self.send(self._reply(user, event.get("text", "")))

    def _reply(self, user_id: str, text: str) -> str:
        conn = db.connect(self._db_path)  # listeners run on bolt worker threads
        try:
            return handle_command(
                conn,
                self.cfg,
                user_id,
                text,
                send_digest_now=lambda: self.send_digest(utcnow(), scheduled=False),
                now=utcnow(),
            )
        except Exception:
            log.exception("command %r failed", text)
            return "Sorry, that command failed. Check the controller logs."
        finally:
            conn.close()
