"""jobs.mirror: the controller clones or fetches mirrors; no network in tests."""

from conftest import REPO
from jingles.config import Config
from jingles.jobs import mirror


def _record(monkeypatch) -> list[dict]:
    calls: list[dict] = []
    monkeypatch.setattr(
        mirror.subprocess, "run", lambda args, **kw: calls.append({"args": args, **kw})
    )
    return calls


def test_clones_on_first_use_and_after_a_partial_clone(cfg: Config, monkeypatch) -> None:
    calls = _record(monkeypatch)
    path = cfg.cluster.mirror_dir(REPO)
    path.mkdir(parents=True)
    (path / "junk").write_text("left by a clone that died")
    mirror.sync_mirror(cfg, REPO, "tok")
    [call] = calls
    url = f"https://github.com/{REPO}.git"
    assert call["args"][-4:] == ["clone", "--mirror", url, str(path)]
    assert not path.exists()  # the partial clone was removed first
    assert call["env"]["GH_TOKEN"] == "tok" and call["check"] is True


def test_fetches_an_existing_mirror(cfg: Config, monkeypatch) -> None:
    calls = _record(monkeypatch)
    path = cfg.cluster.mirror_dir(REPO)
    path.mkdir(parents=True)
    (path / "HEAD").write_text("ref: refs/heads/main\n")
    mirror.sync_mirror(cfg, REPO, "tok")
    assert calls[0]["args"][-5:] == ["-C", str(path), "fetch", "--prune", "origin"]
