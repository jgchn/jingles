"""What both script agents carry: each is one standalone file, so the config.yaml reader,
the api-proxy and model clients, and the git helpers are copies, kept identical here."""

import inspect

import pytest
from script_fakes import load_script

asg = load_script("assigner.py")
cia = load_script("ci_approver.py")

SHARED = [
    "ScriptError", "GitHubError", "GitError", "LLMError", "_require", "setting", "_strings",
    "Proxy", "_decode", "_http_error", "_with_query", "_next_link", "Model", "read_criteria",
    "result_line", "one_line", "ChangedFile", "Git", "changed_files", "glob_regex",
]  # fmt: skip


@pytest.mark.parametrize("name", SHARED)
def test_the_copies_are_identical(name):
    assert inspect.getsource(getattr(asg, name)) == inspect.getsource(getattr(cia, name))
    for const in ("DIFF", "LOW_MEMORY_GIT", "SAFE_GIT"):
        assert getattr(asg, const) == getattr(cia, const)


def test_glob_regex():
    rx = asg.glob_regex(".github/workflows/**")
    assert rx.fullmatch(".github/workflows/ci.yml") and rx.fullmatch(".github/workflows/a/b.yml")
    assert not asg.glob_regex("Makefile").fullmatch("sub/Makefile")
    assert asg.glob_regex("**/*.go").fullmatch("a/b/c.go")
    assert asg.glob_regex("**/*.go").fullmatch("c.go")
    assert not asg.glob_regex("*.go").fullmatch("a/c.go")


def test_result_lines_stay_on_one_line():
    assert asg.result_line("SKIP", "a\n b  (c)") == "ASSIGNER: SKIP (a b (c))"
    assert cia.result_line("NEEDS_LOOK", "x") == "CI_APPROVER: NEEDS_LOOK (x)"
