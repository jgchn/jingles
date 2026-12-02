"""Status page app (owner: web): FastAPI + Jinja2, server-rendered, auto-refresh 30s.

Runs behind the OpenShift OAuth proxy, which authenticates me and sets the
status_page.identity_header; requests whose user isn't in status_page.allowed_users get 403.
Every POST form carries a CSRF token. Each request opens its own db connection.

v0 routes:
  GET  /                              overview: running/queued runs, today's/week's spend, paused,
                                      Slack mode, last and next scheduled digest
  POST /pause, /resume                db.set_paused (the status page's /pr pause and resume)
  POST /digest                        send_digest_now(): an on-demand digest, which doesn't
                                      move the scheduled digest window
  GET  /prs?repo=&state=              PR table
  GET  /prs/{owner}/{name}/{number}   PR detail: runs timeline, transcript and review links
  GET  /runs/{run_id}/transcript      transcript file from the run dir
  GET  /drafts                        pending drafts, newest first
  GET  /drafts/{draft_id}             body + inline comments with checkboxes and edit boxes
  POST /drafts/{draft_id}/post        posting.post_draft(edited body, checked comments);
                                      each unchecked comment ->
                                      db.add_finding_feedback("bad", "dropped_comment")
  POST /drafts/{draft_id}/discard     db.mark_draft_discarded
  POST /drafts/{draft_id}/rereview    discard, then launcher.enqueue(RunRequest(kind=REVIEWER,
                                      trigger=MANUAL, posting=cfg.posting_mode(author)))
  POST /drafts/{draft_id}/comments/{index}/feedback
                                      signal=good|bad -> db.add_finding_feedback("status_page")
  GET  /healthz                       200 "ok" (liveness probe, no auth needed)
"""

import logging
import sqlite3
from collections import Counter
from collections.abc import Callable, Iterator
from contextlib import contextmanager
from dataclasses import dataclass, replace
from datetime import UTC, datetime, time, timedelta
from pathlib import Path
from typing import Annotated, Any

from fastapi import Depends, FastAPI, HTTPException, Request
from fastapi.responses import FileResponse, PlainTextResponse, RedirectResponse, Response
from fastapi.staticfiles import StaticFiles
from fastapi.templating import Jinja2Templates
from markdown_it import MarkdownIt
from markupsafe import Markup

from jingles import db, posting
from jingles.chime.scheduler import next_digest_at
from jingles.config import Config
from jingles.db import RunRecord
from jingles.jobs import TRANSCRIPT_FILE, claude_config
from jingles.types import (
    Draft,
    DraftComment,
    DraftStatus,
    GitHubAPI,
    Launcher,
    PRState,
    RunKind,
    RunRequest,
    RunStatus,
    Trigger,
    split_agent_marker,
    utcnow,
)
from jingles.web.auth import Csrf, identity
from jingles.web.diff import DiffLine, comment_context, parse_diff, severity, split_suggestion

log = logging.getLogger(__name__)

HERE = Path(__file__).parent
SATURDAY = 5  # weeks run Saturday through Friday, like the weekly summary (DESIGN.md 6.2)
SECURITY_HEADERS = {
    "Content-Security-Policy": (
        "default-src 'self'; img-src 'self' data:; script-src 'none'; "
        "frame-ancestors 'none'; form-action 'self'; base-uri 'none'"
    ),
    "X-Content-Type-Options": "nosniff",
    "Referrer-Policy": "same-origin",
}

# PR text is untrusted: raw HTML is escaped, and markdown-it rejects javascript: links.
_md = MarkdownIt("commonmark", {"html": False}).enable(["table", "strikethrough"])

Form = dict[str, str]


@dataclass(frozen=True)
class CommentView:
    index: int
    comment: DraftComment
    severity: str
    location: str
    context: list[tuple[DiffLine, bool]]
    prose: str  # body without the suggestion block
    suggestion: str | None
    before: str | None  # the commented lines the suggestion replaces
    checked: bool
    text: str  # edit box content
    mark: str | None  # latest good/bad mark from the status page


def _location(c: DraftComment) -> str:
    if c.line is None:
        return c.path
    if c.start_line and c.start_line != c.line:
        return f"{c.path}:{c.start_line}-{c.line}"
    return f"{c.path}:{c.line}"


def _safe_url(url: str | None) -> str:
    return url if url and url.startswith("https://") else "#"


def _duration(run: RunRecord) -> str:
    if not (run.started_at and run.finished_at):
        return ""
    secs = int((run.finished_at - run.started_at).total_seconds())
    return f"{secs // 60}m {secs % 60:02d}s"


def _local_midnight(now: datetime, cfg: Config, days_back: int = 0) -> datetime:
    day = now.astimezone(cfg.tz).date() - timedelta(days=days_back)
    return datetime.combine(day, time(), tzinfo=cfg.tz).astimezone(UTC)


def _week_start(now: datetime, cfg: Config) -> datetime:
    weekday = now.astimezone(cfg.tz).weekday()
    return _local_midnight(now, cfg, (weekday - SATURDAY) % 7)


def _last_verdict(runs: list[RunRecord]) -> str | None:
    return next((r.outcome for r in runs if r.kind is RunKind.REVIEWER and r.outcome), None)


def _open_findings(drafts: list[Draft]) -> int | None:
    live = (DraftStatus.PENDING, DraftStatus.POSTING, DraftStatus.POSTED)
    return next((len(d.comments) for d in drafts if d.status in live), None)


def _marks(conn: sqlite3.Connection, draft: Draft) -> dict[tuple[str, int | None, str], str]:
    """Latest status-page mark per finding of this draft (feedback is newest first)."""
    marks: dict[tuple[str, int | None, str], str] = {}
    for f in db.list_finding_feedback(conn):
        if f.draft_id == draft.id and f.source == "status_page":
            marks.setdefault((f.path or "", f.line, f.finding), f.signal)
    return marks


def _edited(form: Form, key: str, default: str) -> str:
    return form.get(key, default).replace("\r\n", "\n").strip()


NOTICES = {
    "paused": "Paused: no new Jobs will start. Running Jobs will finish.",
    "resumed": "Resumed: Jobs will start again.",
    "digest-sent": "Digest sent to your Slack DM.",
}
DIGEST_FAILED = "Couldn't send the digest; check the controller logs."


def create_app(
    cfg: Config,
    db_path: Path,
    github: GitHubAPI,
    launcher: Launcher,
    send_digest_now: Callable[[], None] | None = None,
) -> FastAPI:
    app = FastAPI(docs_url=None, redoc_url=None, openapi_url=None)
    app.state.clock = utcnow  # tests replace it
    app.mount("/static", StaticFiles(directory=HERE / "static"), name="static")
    csrf = Csrf()

    templates = Jinja2Templates(directory=HERE / "templates")
    env = templates.env
    env.filters["md"] = lambda text: Markup(_md.render(text or ""))
    env.filters["when"] = lambda d: d.astimezone(cfg.tz).strftime("%b %-d %H:%M") if d else ""
    env.filters["safe_url"] = _safe_url
    env.filters["duration"] = _duration
    env.filters["config_url"] = lambda sha: claude_config.commit_url(cfg, sha)
    env.filters["usd"] = lambda v: f"${v:,.2f}" if v is not None else ""

    @contextmanager
    def open_db() -> Iterator[sqlite3.Connection]:
        conn = db.connect(db_path)
        try:
            yield conn
        finally:
            conn.close()

    def render(request: Request, name: str, status: int = 200, **ctx: Any) -> Response:
        user = request.state.user
        ctx |= {"user": user, "csrf": csrf.token(user), "repos": cfg.repos}
        return templates.TemplateResponse(request, name, ctx, status_code=status)

    def redirect(path: str) -> Response:
        return RedirectResponse(path, status_code=303)

    async def checked_form(request: Request) -> Form:
        form = await request.form()
        data = {k: v for k, v in form.multi_items() if isinstance(v, str)}
        if not csrf.check(request.state.user, data.get("csrf", "")):
            raise HTTPException(403, "invalid CSRF token; reload the page and try again")
        return data

    CheckedForm = Annotated[Form, Depends(checked_form)]

    def get_draft(conn: sqlite3.Connection, draft_id: int) -> Draft:
        draft = db.get_draft(conn, draft_id)
        if draft is None:
            raise HTTPException(404, "no such draft")
        return draft

    @app.middleware("http")
    async def guard(request: Request, call_next: Callable) -> Response:
        if request.url.path != "/healthz":
            user = identity(request, cfg.status_page.identity_header, cfg.status_page.allowed_users)
            if user is None:
                return PlainTextResponse("forbidden", status_code=403, headers=SECURITY_HEADERS)
            request.state.user = user
        response = await call_next(request)
        response.headers.update(SECURITY_HEADERS)
        return response

    @app.get("/healthz")
    def healthz() -> PlainTextResponse:
        return PlainTextResponse("ok")

    def overview_page(
        request: Request, notice: str = "", error: str = "", status: int = 200
    ) -> Response:
        now = app.state.clock()
        with open_db() as conn:
            return render(
                request,
                "overview.html",
                status,
                refresh=not error,
                notice=notice,
                error=error,
                slack_mode=cfg.slack.mode,
                can_digest=send_digest_now is not None,
                last_digest=db.get_kv_time(conn, db.KV_LAST_DIGEST_AT),
                next_digest=next_digest_at(cfg, now),
                running=db.list_runs(conn, statuses=[RunStatus.RUNNING]),
                queued=db.list_runs(conn, statuses=[RunStatus.QUEUED], oldest_first=True),
                spend_today=db.spend_since(conn, _local_midnight(now, cfg)),
                spend_week=db.spend_since(conn, _week_start(now, cfg)),
                budget_day=cfg.limits.daily_budget_usd,
                budget_week=cfg.limits.daily_budget_usd * 7,
                paused=db.is_paused(conn),
                pending_drafts=db.count_pending_drafts(conn),
            )

    @app.get("/")
    def overview(request: Request, done: str = "") -> Response:
        return overview_page(request, notice=NOTICES.get(done, ""))

    @app.post("/pause")
    def pause(_: CheckedForm) -> Response:
        with open_db() as conn:
            db.set_paused(conn, True)
        return redirect("/?done=paused")

    @app.post("/resume")
    def resume(_: CheckedForm) -> Response:
        with open_db() as conn:
            db.set_paused(conn, False)
        return redirect("/?done=resumed")

    @app.post("/digest")
    def digest_now(request: Request, _: CheckedForm) -> Response:
        if send_digest_now is None:
            raise HTTPException(404, "digest sending is not configured")
        try:
            send_digest_now()  # scheduled=False: the next 8 AM digest's window stays put
        except Exception:
            log.exception("on-demand digest failed")
            return overview_page(request, error=DIGEST_FAILED, status=502)
        return redirect("/?done=digest-sent")

    @app.get("/prs")
    def pr_table(request: Request, repo: str = "", state: str = "") -> Response:
        # Default view hides UNTRACKED (digest-only) PRs; pick the state to see them.
        states = (
            [PRState(state)]
            if state in PRState.__members__
            else [s for s in PRState if s is not PRState.UNTRACKED]
        )
        with open_db() as conn:
            rows = []
            for pr in db.list_prs(conn, repo or None, states):
                runs = db.list_runs(conn, pr.repo, pr.number, limit=20)
                drafts = db.list_drafts(conn, None, pr.repo, pr.number)
                rows.append((pr, _last_verdict(runs), _open_findings(drafts)))
            return render(
                request,
                "prs.html",
                refresh=True,
                rows=rows,
                repo=repo,
                state=state,
                states=list(PRState),
            )

    @app.get("/prs/{owner}/{name}/{number}")
    def pr_detail(request: Request, owner: str, name: str, number: int) -> Response:
        repo = f"{owner}/{name}"
        with open_db() as conn:
            pr = db.get_pr(conn, repo, number)
            if pr is None:
                raise HTTPException(404, "PR not tracked")
            runs = db.list_runs(conn, repo, number, limit=200)
            drafts = db.list_drafts(conn, None, repo, number)
            return render(
                request,
                "pr.html",
                pr=pr,
                runs=runs,
                drafts=drafts,
                draft_by_run={d.run_id: d for d in drafts},
                verdict=_last_verdict(runs),
            )

    @app.get("/runs/{run_id}/transcript")
    def transcript(run_id: int) -> Response:
        with open_db() as conn:
            run = db.get_run(conn, run_id)
        if run is None:
            raise HTTPException(404, "no such run")
        # Always the run dir's own transcript: the stored transcript_path came from the
        # agent pod, and a symlink there could point anywhere on the PVC (e.g. the db).
        path = cfg.cluster.run_dir(run_id) / TRANSCRIPT_FILE
        if path.is_symlink() or not path.is_file():
            raise HTTPException(404, "transcript not found")
        return FileResponse(path, media_type="text/plain; charset=utf-8")

    @app.get("/drafts")
    def draft_list(request: Request) -> Response:
        with open_db() as conn:
            rows = []
            for d in db.list_drafts(conn):
                pr = db.get_pr(conn, d.repo, d.number)
                run = db.get_run(conn, d.run_id)
                counts = Counter(severity(c.body) for c in d.comments)
                stale = pr is not None and pr.head_sha != d.commit_id
                rows.append((d, pr, run.outcome if run else None, counts, stale))
            return render(request, "drafts.html", refresh=True, rows=rows)

    def draft_page(
        request: Request,
        conn: sqlite3.Connection,
        draft: Draft,
        form: Form | None = None,
        status: int = 200,
        error: str | None = None,
        notice: str | None = None,
    ) -> Response:
        """Render a draft; form carries unsaved edits to keep after an error or a mark."""
        pr = db.get_pr(conn, draft.repo, draft.number)
        run = db.get_run(conn, draft.run_id)
        pending = draft.status is DraftStatus.PENDING
        try:
            files, diff_error = parse_diff(github.get_pr_diff(draft.repo, draft.number)), None
        except Exception as e:  # display only; the draft is still reviewable without context
            log.warning("diff fetch failed for %s#%d: %s", draft.repo, draft.number, e)
            files, diff_error = {}, "Couldn't load the PR diff, so no context lines are shown."
        marks = _marks(conn, draft)
        comments = []
        for i, c in enumerate(draft.comments):
            ctx = comment_context(files, c)
            prose, suggestion = split_suggestion(c.body)
            before = "\n".join(d.text for d, hit in ctx if hit and d.kind != "del")
            comments.append(
                CommentView(
                    index=i,
                    comment=c,
                    severity=severity(c.body),
                    location=_location(c),
                    context=ctx,
                    prose=prose,
                    suggestion=suggestion,
                    before=before if ctx else None,
                    checked=form is None or f"include_{i}" in form,
                    text=_edited(form or {}, f"comment_{i}", c.body),
                    mark=marks.get((c.path, c.line, c.body)),
                )
            )
        body_text, _ = split_agent_marker(draft.body)
        return render(
            request,
            "draft.html",
            status,
            draft=draft,
            pr=pr,
            run=run,
            pending=pending,
            stale=pr is not None and pr.head_sha != draft.commit_id,
            body_text=_edited(form or {}, "body", body_text) if pending else body_text,
            comments=comments,
            diff_error=diff_error,
            error=error,
            notice=notice,
        )

    @app.get("/drafts/{draft_id}")
    def draft_view(request: Request, draft_id: int) -> Response:
        with open_db() as conn:
            return draft_page(request, conn, get_draft(conn, draft_id))

    @app.post("/drafts/{draft_id}/post")
    def post_draft(request: Request, draft_id: int, form: CheckedForm) -> Response:
        with open_db() as conn:
            draft = get_draft(conn, draft_id)
            text, _ = split_agent_marker(draft.body)
            kept, dropped = [], []
            for i, c in enumerate(draft.comments):
                edited = _edited(form, f"comment_{i}", c.body)
                if f"include_{i}" in form and edited:
                    kept.append(replace(c, body=edited))
                else:
                    dropped.append(c)
            now = app.state.clock()
            try:
                # The conditional claim inside lets exactly one click post; a second click,
                # or a draft superseded meanwhile, just sees the result.
                body = _edited(form, "body", text)
                url = posting.post_draft(conn, github, draft, body, kept, now)
            except Exception as e:  # keep the edits on screen
                log.exception("post_review failed for draft %d", draft_id)
                draft = get_draft(conn, draft_id)
                msg = f"GitHub didn't accept the review: {e}"
                return draft_page(request, conn, draft, form, status=502, error=msg)
            if url is None:
                return redirect(f"/drafts/{draft_id}")
            for c in dropped:
                db.add_finding_feedback(
                    conn,
                    draft.repo,
                    draft.number,
                    c.body,
                    "bad",
                    "dropped_comment",
                    now,
                    run_id=draft.run_id,
                    draft_id=draft_id,
                    path=c.path,
                    line=c.line,
                )
        return redirect(f"/drafts/{draft_id}")

    @app.post("/drafts/{draft_id}/discard")
    def discard_draft(draft_id: int, _: CheckedForm) -> Response:
        with open_db() as conn:
            db.mark_draft_discarded(conn, draft_id)
        return redirect("/drafts")

    @app.post("/drafts/{draft_id}/rereview")
    def rereview_draft(draft_id: int, _: CheckedForm) -> Response:
        with open_db() as conn:
            draft = get_draft(conn, draft_id)
            pr = db.get_pr(conn, draft.repo, draft.number)
            if pr is None:
                raise HTTPException(409, "PR is not tracked; can't start a review")
            if not db.mark_draft_discarded(conn, draft_id):
                return redirect(f"/drafts/{draft_id}")
            launcher.enqueue(
                RunRequest(
                    draft.repo,
                    draft.number,
                    RunKind.REVIEWER,
                    Trigger.MANUAL,
                    pr.head_sha,
                    cfg.posting_mode(pr.author),
                )
            )
        return redirect(f"/prs/{draft.repo}/{draft.number}")

    @app.post("/drafts/{draft_id}/comments/{index}/feedback")
    def mark_finding(request: Request, draft_id: int, index: int, form: CheckedForm) -> Response:
        signal = form.get("signal")
        if signal not in ("good", "bad"):
            raise HTTPException(400, "signal must be good or bad")
        with open_db() as conn:
            draft = get_draft(conn, draft_id)
            if not 0 <= index < len(draft.comments):
                raise HTTPException(404, "no such comment")
            c = draft.comments[index]
            if _marks(conn, draft).get((c.path, c.line, c.body)) != signal:  # ignore resubmits
                db.add_finding_feedback(
                    conn,
                    draft.repo,
                    draft.number,
                    c.body,
                    signal,
                    "status_page",
                    app.state.clock(),
                    run_id=draft.run_id,
                    draft_id=draft_id,
                    path=c.path,
                    line=c.line,
                )
            # Re-render instead of redirecting so unsaved edits in the form survive.
            edits = form if draft.status is DraftStatus.PENDING else None
            return draft_page(request, conn, draft, edits, notice=f"Marked finding as {signal}.")

    return app
