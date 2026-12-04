"""deploy/configure.sh renders a kustomize overlay from jingles.env, client-side only."""

import base64
import os
import shutil
import subprocess
import sys
from pathlib import Path

import pytest
import yaml

from conftest import REPO_ROOT

KUBE = shutil.which("oc") or shutil.which("kubectl")
pytestmark = pytest.mark.skipif(not KUBE, reason="needs oc or kubectl")

SHA = "0123456789abcdef0123456789abcdef01234567"
DIGEST = "sha256:" + "ab" * 32
SECRETS = {
    "GITHUB_TOKEN": "dummy-gh-SECRET1",
    "GITHUB_READ_TOKEN": "dummy-gh-read-SECRET5",
    "LITELLM_KEY": "dummy-llm-SECRET2",
    "SLACK_BOT_TOKEN": "xoxb-dummy-SECRET3",
    "SLACK_APP_TOKEN": "xapp-dummy-SECRET4",
    "SLACK_WEBHOOK_URL": "https://hooks.slack.com/triggers/T0TEST/1/dummySECRET6",
}
VALUES = {
    **SECRETS,
    "NAMESPACE": "other-ns",
    "IMAGE": f"registry.test:5000/team/jingles:{SHA}",
    "CLAUDE_CONFIG_REF": "stable",
    "LITELLM_BASE_URL": "https://litellm.test",
    "LITELLM_IP": "10.1.2.3",
    "LITELLM_PORT": "4000",
    "LITELLM_MODEL_ALIAS": "opus-proxy",
    "DEPS_EGRESS_CIDRS": "10.9.0.0/16, 10.8.0.0/24",
    "STORAGE_CLASS": "rwx-test",
    "SLACK_DM_USER": "U123",
    "SLACK_TEAM_CHANNEL": "#team",
    "CONTROL_ISSUE": "someone/control#7",
}


@pytest.fixture
def deploy(tmp_path: Path) -> Path:
    """A copy of deploy/ (so generated/ lands in tmp) with a filled-in jingles.env."""
    d = tmp_path / "deploy"
    shutil.copytree(REPO_ROOT / "deploy", d, ignore=shutil.ignore_patterns("generated", "*.env"))
    lines = []
    for line in (d / "jingles.env.example").read_text().splitlines():
        key = line.split("=", 1)[0]
        lines.append(f"{key}={VALUES[key]}" if key in VALUES else line)
    (d / "jingles.env").write_text("\n".join(lines) + "\n")
    return d


def _set(deploy: Path, **values: str) -> None:
    """Replace (or add) KEY=value lines in jingles.env."""
    lines = [
        line
        for line in (deploy / "jingles.env").read_text().splitlines()
        if line.split("=", 1)[0] not in values
    ]
    lines += [f"{k}={v}" for k, v in values.items()]
    (deploy / "jingles.env").write_text("\n".join(lines) + "\n")


def _build(deploy: Path) -> dict:
    built = subprocess.run(
        ["kubectl" if shutil.which("kubectl") else KUBE, "kustomize", str(deploy / "generated")],
        capture_output=True,
        text=True,
        check=True,
    ).stdout
    return {(d["kind"], d["metadata"]["name"]): d for d in yaml.safe_load_all(built)}


def _secret(docs: dict, name: str) -> dict[str, str]:
    return {k: base64.b64decode(v).decode() for k, v in docs[("Secret", name)]["data"].items()}


def _run(deploy: Path) -> subprocess.CompletedProcess:
    env = {**os.environ, "PYTHON": sys.executable}
    return subprocess.run(
        [str(deploy / "configure.sh")], capture_output=True, text=True, env=env, timeout=60
    )


def test_renders_overlay_without_printing_secrets(deploy: Path) -> None:
    proc = _run(deploy)
    assert proc.returncode == 0, proc.stderr
    assert "oc apply -k deploy/generated" in proc.stdout
    for secret in SECRETS.values():
        assert secret not in proc.stdout + proc.stderr
    docs = _build(deploy)
    assert {d["metadata"].get("namespace") for d in docs.values()} == {"other-ns"}
    for name, key, value in [
        ("jingles-github", "GITHUB_TOKEN", SECRETS["GITHUB_TOKEN"]),
        ("jingles-github-read", "GITHUB_READ_TOKEN", SECRETS["GITHUB_READ_TOKEN"]),
    ]:
        assert _secret(docs, name)[key] == value
    # Webhook mode is the default: the Slack Secret holds only the webhook URL.
    assert _secret(docs, "jingles-slack") == {"SLACK_WEBHOOK_URL": SECRETS["SLACK_WEBHOOK_URL"]}
    secret_paths = [deploy / "generated/secrets", *(deploy / "generated/secrets").rglob("*")]
    assert all(p.stat().st_mode & 0o077 == 0 for p in secret_paths)
    config = yaml.safe_load(docs[("ConfigMap", "jingles-config")]["data"]["config.yaml"])
    assert config["cluster"]["image"] == VALUES["IMAGE"] and config["namespace"] == "other-ns"
    assert "status_page" not in config and config["control"]["issue"] == "someone/control#7"
    assert config["llm"]["litellm_aliases"] == {"claude-opus-5-5": "opus-proxy"}
    assert config["cluster"]["claude_config_ref"] == "stable"
    assert config["cluster"]["claude_config_repo"] == "https://github.com/jgchn/jingles"  # default
    assert config["slack"]["mode"] == "webhook" and config["slack"]["dm_user"] == ""
    assert not any(
        s in docs[("ConfigMap", "jingles-config")]["data"]["config.yaml"] for s in SECRETS.values()
    )
    egress = docs[("NetworkPolicy", "jingles-agent-egress")]["spec"]["egress"][3]
    assert egress == {
        "to": [{"ipBlock": {"cidr": "10.1.2.3/32"}}],
        "ports": [{"protocol": "TCP", "port": 4000}],
    }
    agent_egress = docs[("NetworkPolicy", "jingles-agent-egress")]["spec"]["egress"]
    assert len(agent_egress) == 4  # DNS, sandbox API, GitHub, LiteLLM; no registries
    deps = docs[("NetworkPolicy", "jingles-deps-egress")]["spec"]
    assert deps["podSelector"]["matchLabels"] == {"jingles.io/role": "deps"}
    assert deps["egress"][1] == {
        "to": [{"ipBlock": {"cidr": "10.9.0.0/16"}}, {"ipBlock": {"cidr": "10.8.0.0/24"}}],
        "ports": [{"protocol": "TCP", "port": 443}],
    }
    assert docs[("PersistentVolumeClaim", "jingles-data")]["spec"]["storageClassName"] == (
        "rwx-test"
    )
    pod = docs[("Deployment", "jingles-controller")]["spec"]["template"]["spec"]
    assert pod["containers"][0]["image"] == VALUES["IMAGE"]
    assert len(pod["containers"]) == 1  # no sidecar
    for probe in ("livenessProbe", "readinessProbe"):
        assert pod["containers"][0][probe]["httpGet"] == {"path": "/healthz", "port": "health"}
    ports = {p["name"]: p["containerPort"] for p in pod["containers"][0]["ports"]}
    assert ports == {"health": 8080, "sandbox-api": 8081}
    # Nothing is routed: one internal Service, the sandbox API, open only to agent pods.
    assert not any(k == "Route" for k, _ in docs)
    assert [n for k, n in docs if k == "Service"] == ["jingles-controller-internal"]
    assert not any(n == "jingles-oauth-proxy" for _, n in docs)
    ingress = docs[("NetworkPolicy", "jingles-controller-ingress")]["spec"]["ingress"]
    assert ingress == [
        {
            "from": [
                {
                    "podSelector": {
                        "matchLabels": {
                            "app.kubernetes.io/name": "jingles",
                            "jingles.io/role": "agent",
                        }
                    }
                }
            ],
            "ports": [{"protocol": "TCP", "port": 8081}],
        }
    ]
    controller_env = {e["name"]: e for e in pod["containers"][0]["env"]}
    assert controller_env["GITHUB_TOKEN"]["valueFrom"]["secretKeyRef"]["name"] == "jingles-github"
    ref = controller_env["GITHUB_READ_TOKEN"]["valueFrom"]["secretKeyRef"]  # the control issue
    assert ref == {"name": "jingles-github-read", "key": "GITHUB_READ_TOKEN"}
    for key in ("SLACK_WEBHOOK_URL", "SLACK_BOT_TOKEN", "SLACK_APP_TOKEN"):  # either mode works
        ref = controller_env[key]["valueFrom"]["secretKeyRef"]
        assert ref == {"name": "jingles-slack", "key": key, "optional": True}
    binding = next(d for (k, _), d in docs.items() if k == "RoleBinding")
    assert binding["subjects"][0]["namespace"] == "other-ns"
    verify = subprocess.run(
        [
            "kubectl" if shutil.which("kubectl") else KUBE,
            "kustomize",
            str(deploy / "generated/verify"),
        ],
        capture_output=True,
        text=True,
        check=True,
    ).stdout
    assert f"registry.test:5000/team/jingles:{SHA}" in verify


def test_app_mode_renders_tokens_and_dm_user(deploy: Path) -> None:
    _set(deploy, SLACK_MODE="app", SLACK_WEBHOOK_URL="")
    proc = _run(deploy)
    assert proc.returncode == 0, proc.stderr
    for secret in SECRETS.values():
        assert secret not in proc.stdout + proc.stderr
    docs = _build(deploy)
    assert _secret(docs, "jingles-slack") == {
        "SLACK_BOT_TOKEN": SECRETS["SLACK_BOT_TOKEN"],
        "SLACK_APP_TOKEN": SECRETS["SLACK_APP_TOKEN"],
    }
    config = yaml.safe_load(docs[("ConfigMap", "jingles-config")]["data"]["config.yaml"])
    assert config["slack"]["mode"] == "app" and config["slack"]["dm_user"] == "U123"


@pytest.mark.parametrize(
    "values,missing,not_missing",
    [
        (
            {"SLACK_WEBHOOK_URL": "REPLACE_ME", "SLACK_BOT_TOKEN": "", "SLACK_DM_USER": ""},
            ["SLACK_WEBHOOK_URL"],
            ["SLACK_BOT_TOKEN", "SLACK_APP_TOKEN", "SLACK_DM_USER"],
        ),
        (
            {
                "SLACK_MODE": "app",
                "SLACK_WEBHOOK_URL": "",
                "SLACK_BOT_TOKEN": "",
                "SLACK_DM_USER": "",
            },
            ["SLACK_BOT_TOKEN", "SLACK_DM_USER"],
            ["SLACK_WEBHOOK_URL", "SLACK_APP_TOKEN"],
        ),
    ],
)
def test_slack_keys_required_per_mode(deploy: Path, values, missing, not_missing) -> None:
    _set(deploy, **values)
    proc = _run(deploy)
    assert proc.returncode != 0 and not (deploy / "generated").exists()
    assert all(k in proc.stderr for k in missing)
    assert not any(k in proc.stderr for k in not_missing)
    for secret in SECRETS.values():
        assert secret not in proc.stdout + proc.stderr


@pytest.mark.parametrize("url", ["http://hooks.slack.com/x/SECRET7", "https://evil.test/SECRET7"])
def test_bad_webhook_url_fails_without_printing_it(deploy: Path, url: str) -> None:
    _set(deploy, SLACK_WEBHOOK_URL=url)
    proc = _run(deploy)
    assert proc.returncode != 0 and "must start with https://hooks.slack.com/" in proc.stderr
    assert "SECRET7" not in proc.stdout + proc.stderr


def test_unknown_slack_mode_fails(deploy: Path) -> None:
    _set(deploy, SLACK_MODE="email")
    proc = _run(deploy)
    assert proc.returncode != 0 and "SLACK_MODE must be webhook or app" in proc.stderr


def test_missing_and_placeholder_values_fail_clearly(deploy: Path) -> None:
    env = (deploy / "jingles.env").read_text()
    env = env.replace(f"LITELLM_KEY={SECRETS['LITELLM_KEY']}", "LITELLM_KEY=REPLACE_ME")
    env = env.replace("LITELLM_IP=10.1.2.3\n", "")
    (deploy / "jingles.env").write_text(env)
    proc = _run(deploy)
    assert proc.returncode != 0
    assert "LITELLM_KEY" in proc.stderr and "LITELLM_IP" in proc.stderr
    assert "GITHUB_TOKEN" not in proc.stderr
    assert not (deploy / "generated").exists()
    for secret in SECRETS.values():
        assert secret not in proc.stdout + proc.stderr


def test_status_page_keys_are_ignored_and_control_issue_can_be_disabled(deploy: Path) -> None:
    _set(deploy, STATUS_PAGE_HOST="x.apps.test", OAUTH_PROXY_COOKIE_SECRET="s" * 32)
    _set(deploy, CONTROL_ISSUE="")
    proc = _run(deploy)
    assert proc.returncode == 0, proc.stderr
    assert "ignoring STATUS_PAGE_HOST" in proc.stderr and "s" * 32 not in proc.stderr
    config = yaml.safe_load((deploy / "generated/config.yaml").read_text())
    assert config["control"]["issue"] == ""


def test_bad_control_issue_fails(deploy: Path) -> None:
    _set(deploy, CONTROL_ISSUE="https://github.com/jgchn/jingles/issues/1")
    proc = _run(deploy)
    assert proc.returncode != 0 and "CONTROL_ISSUE must be owner/repo#number" in proc.stderr


def test_unknown_key_fails(deploy: Path) -> None:
    with open(deploy / "jingles.env", "a") as f:
        f.write("GITHUB_TOKNE=typo\n")
    proc = _run(deploy)
    assert proc.returncode != 0 and "GITHUB_TOKNE" in proc.stderr


def test_storage_class_is_required(deploy: Path) -> None:
    env = (deploy / "jingles.env").read_text().replace("STORAGE_CLASS=rwx-test", "")
    (deploy / "jingles.env").write_text(env + "STORAGE_CLASS=REPLACE_ME_RWX_STORAGE_CLASS\n")
    proc = _run(deploy)
    assert proc.returncode != 0 and "STORAGE_CLASS" in proc.stderr


def test_bad_deps_cidr_fails(deploy: Path) -> None:
    env = (deploy / "jingles.env").read_text()
    (deploy / "jingles.env").write_text(env.replace("10.8.0.0/24", "10.8.0.1"))
    proc = _run(deploy)
    assert proc.returncode != 0 and "10.8.0.1" in proc.stderr


def _set_image(deploy: Path, image: str) -> subprocess.CompletedProcess:
    env = (deploy / "jingles.env").read_text().replace(VALUES["IMAGE"], image)
    (deploy / "jingles.env").write_text(env)
    return _run(deploy)


@pytest.mark.parametrize(
    "image",
    [
        "ghcr.io/jgchn/jingles:main",
        "ghcr.io/jgchn/jingles:latest",
        "ghcr.io/jgchn/jingles:1.2.3",
        "ghcr.io/jgchn/jingles:0123456",
        "ghcr.io/jgchn/jingles",
        "registry.test:5000/team/jingles",
        "ghcr.io/jgchn/jingles@sha256:abc",
    ],
)
def test_image_must_be_a_sha_tag_or_digest(deploy: Path, image: str) -> None:
    proc = _set_image(deploy, image)
    assert proc.returncode != 0 and "IMAGE" in proc.stderr
    assert "commit sha" in proc.stderr and not (deploy / "generated").exists()


def test_image_digest_renders(deploy: Path) -> None:
    proc = _set_image(deploy, f"registry.test:5000/team/jingles@{DIGEST}")
    assert proc.returncode == 0, proc.stderr
    built = subprocess.run(
        ["kubectl" if shutil.which("kubectl") else KUBE, "kustomize", str(deploy / "generated")],
        capture_output=True,
        text=True,
        check=True,
    ).stdout
    docs = {(d["kind"], d["metadata"]["name"]): d for d in yaml.safe_load_all(built)}
    (controller,) = docs[("Deployment", "jingles-controller")]["spec"]["template"]["spec"][
        "containers"
    ]
    assert controller["image"] == f"registry.test:5000/team/jingles@{DIGEST}"
    assert controller["imagePullPolicy"] == "IfNotPresent"


def test_fixer_is_off_by_default_and_on_enables_it_for_me(deploy: Path) -> None:
    assert _run(deploy).returncode == 0
    config = yaml.safe_load((deploy / "generated/config.yaml").read_text())
    assert config["fixer"]["authors"] == []
    _set(deploy, FIXER="on")
    assert _run(deploy).returncode == 0
    config = yaml.safe_load((deploy / "generated/config.yaml").read_text())
    assert config["fixer"]["authors"] == ["jgchn"]


def test_assigner_is_off_by_default_and_on_enables_it(deploy: Path) -> None:
    assert _run(deploy).returncode == 0
    config = yaml.safe_load((deploy / "generated/config.yaml").read_text())
    assert config["assigner"]["enabled"] is False
    assert config["llm"]["litellm_aliases"].keys() >= {"claude-opus-5-5"}
    _set(deploy, ASSIGNER="on")
    assert _run(deploy).returncode == 0
    config = yaml.safe_load((deploy / "generated/config.yaml").read_text())
    assert config["assigner"]["enabled"] is True


def test_bad_assigner_value_fails(deploy: Path) -> None:
    _set(deploy, ASSIGNER="yes")
    proc = _run(deploy)
    assert proc.returncode != 0 and "ASSIGNER must be on or off" in proc.stderr


def test_ci_approver_is_off_by_default_and_on_enables_it(deploy: Path) -> None:
    assert _run(deploy).returncode == 0
    config = yaml.safe_load((deploy / "generated/config.yaml").read_text())
    assert config["ci_approver"]["enabled"] is False
    assert config["ci_approver"]["mode"] == "suggest"
    _set(deploy, CI_APPROVER="on")
    assert _run(deploy).returncode == 0
    config = yaml.safe_load((deploy / "generated/config.yaml").read_text())
    assert config["ci_approver"]["enabled"] is True
    assert config["ci_approver"]["mode"] == "suggest"


def test_ci_approver_auto_enables_it_in_auto_mode(deploy: Path) -> None:
    _set(deploy, CI_APPROVER="auto")
    assert _run(deploy).returncode == 0
    config = yaml.safe_load((deploy / "generated/config.yaml").read_text())
    assert config["ci_approver"]["enabled"] is True
    assert config["ci_approver"]["mode"] == "auto"


def test_bad_ci_approver_value_fails(deploy: Path) -> None:
    _set(deploy, CI_APPROVER="yes")
    proc = _run(deploy)
    assert proc.returncode != 0 and "CI_APPROVER must be on, auto, or off" in proc.stderr


def test_bad_fixer_value_fails(deploy: Path) -> None:
    _set(deploy, FIXER="yes")
    proc = _run(deploy)
    assert proc.returncode != 0 and "FIXER must be on or off" in proc.stderr
