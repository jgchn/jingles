"""What both script agents carry: each is one standalone file, so the config.yaml reader,
the api-proxy and model clients, and the git helpers are copies, kept identical here."""

import inspect

import pytest
from script_fakes import REPO_ROOT, load_script

asg = load_script("assigner.py")
cia = load_script("ci_approver.py")

SHARED = [
    "ScriptError", "GitHubError", "GitError", "LLMError", "YAMLError", "_require", "setting",
    "_strings", "read_yaml_sections", "_yaml_lines", "_is_item", "_split_key", "_value",
    "_mapping", "_sequence", "_scalar", "_cut_comment", "_plain", "_quoted", "_flow_list",
    "Proxy", "_decode", "_http_error", "_with_query", "_next_link", "Model", "read_criteria",
    "result_line", "one_line", "ChangedFile", "Git", "changed_files", "glob_regex",
]  # fmt: skip


@pytest.mark.parametrize("name", SHARED)
def test_the_copies_are_identical(name):
    assert inspect.getsource(getattr(asg, name)) == inspect.getsource(getattr(cia, name))
    for const in ("DIFF", "LOW_MEMORY_GIT", "SAFE_GIT", "_INT"):
        assert getattr(asg, const) == getattr(cia, const)


EXAMPLE = """\
# comment
owner: jgchn   # trailing
repos:
- inference-sim/inference-sim
- 'o/r'
review:
  posting:
    my_prs: manual
  include_team_requests: false
  ignore_checks: []
assigner:
  max_diff_chars: 20_000
  sensitive_paths:
    - .github/workflows/**
    - "**/go.mod"   # quoted: * starts an alias
  flow: [a, "b c", 'd''e']
  empty: {}
  none:
agents:
  x:
    subjects: >
      subject.author == me
scopes: { anything: [goes, here] }
"""


def test_the_yaml_reader_reads_the_sections_asked_for():
    doc = asg.read_yaml_sections(EXAMPLE, {"owner", "repos", "review", "assigner"})
    assert doc == {
        "owner": "jgchn",
        "repos": ["inference-sim/inference-sim", "o/r"],
        "review": {
            "posting": {"my_prs": "manual"},
            "include_team_requests": False,
            "ignore_checks": [],
        },
        "assigner": {
            "max_diff_chars": 20000,
            "sensitive_paths": [".github/workflows/**", "**/go.mod"],
            "flow": ["a", "b c", "d'e"],
            "empty": {},
            "none": None,
        },
    }


@pytest.mark.parametrize(
    ("text", "error"),
    [
        ("assigner:\n  sensitive_paths:\n    - **/go.mod\n", "not supported"),
        ("assigner:\n  x: &anchor 1\n", "not supported"),
        ("assigner:\n  x: |\n    text\n", "a key has both"),  # a block scalar
        ("assigner:\n  x: {a: 1}\n", "not supported"),
        ("assigner:\n  x:\n    - a: 1\n", "mappings inside values"),
        ("assigner:\n  x: 1\n  x: 2\n", "appears twice"),
        ("assigner:\n  x: 1\n   y: 2\n", "a key has both"),
        ('assigner:\n  x: "open\n', "unterminated"),
    ],
)
def test_the_yaml_reader_refuses_what_it_does_not_read(text, error):
    with pytest.raises(asg.YAMLError, match=error):
        asg.read_yaml_sections(text, {"assigner"})


def test_a_setting_of_the_wrong_type_is_an_error(tmp_path):
    path = tmp_path / "config.yaml"
    path.write_text("owner: jgchn\nrepos: [a/b]\nassigner:\n  max_diff_chars: lots\n")
    with pytest.raises(asg.ScriptError, match="max_diff_chars must be a int"):
        asg.load_settings(path)


def test_the_engine_test_config_reads_too():
    path = REPO_ROOT / "engine" / "internal" / "config" / "testdata" / "base.yaml"
    assert asg.load_settings(path).owner == cia.load_settings(path).owner == "jgchn"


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
