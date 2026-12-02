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
    "OAUTH_PROXY_COOKIE_SECRET": "abcdefghijklmnopqrstuvwxyzSECRET",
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
    "STATUS_PAGE_HOST": "jingles.apps.test",
    "ALLOWED_USER": "me",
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
    built = subprocess.run(
        ["kubectl" if shutil.which("kubectl") else KUBE, "kustomize", str(deploy / "generated")],
        capture_output=True,
        text=True,
        check=True,
    ).stdout
    docs = {(d["kind"], d["metadata"]["name"]): d for d in yaml.safe_load_all(built)}
    assert {d["metadata"].get("namespace") for d in docs.values()} == {"other-ns"}
    for name, key, value in [
        ("jingles-github", "GITHUB_TOKEN", SECRETS["GITHUB_TOKEN"]),
        ("jingles-github-read", "GITHUB_READ_TOKEN", SECRETS["GITHUB_READ_TOKEN"]),
        ("jingles-slack", "SLACK_APP_TOKEN", SECRETS["SLACK_APP_TOKEN"]),
        ("jingles-oauth-proxy", "session_secret", SECRETS["OAUTH_PROXY_COOKIE_SECRET"]),
    ]:
        assert base64.b64decode(docs[("Secret", name)]["data"][key]).decode() == value
    secret_paths = [deploy / "generated/secrets", *(deploy / "generated/secrets").rglob("*")]
    assert all(p.stat().st_mode & 0o077 == 0 for p in secret_paths)
    config = yaml.safe_load(docs[("ConfigMap", "jingles-config")]["data"]["config.yaml"])
    assert config["cluster"]["image"] == VALUES["IMAGE"] and config["namespace"] == "other-ns"
    assert config["status_page"]["allowed_users"] == ["me"]
    assert config["llm"]["litellm_aliases"] == {"claude-opus-5-5": "opus-proxy"}
    assert config["cluster"]["claude_config_ref"] == "stable"
    assert config["cluster"]["claude_config_repo"] == "https://github.com/jgchn/jingles"  # default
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
    for probe in ("livenessProbe", "readinessProbe"):
        assert pod["containers"][0][probe]["httpGet"] == {"path": "/healthz", "port": 4180}
    controller_env = {e["name"] for e in pod["containers"][0]["env"]}
    assert "GITHUB_TOKEN" in controller_env and "GITHUB_READ_TOKEN" not in controller_env
    assert '"namespace":"other-ns"' in pod["containers"][1]["args"][5]
    assert docs[("Route", "jingles")]["spec"]["host"] == "jingles.apps.test"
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


def test_missing_and_placeholder_values_fail_clearly(deploy: Path) -> None:
    env = (deploy / "jingles.env").read_text()
    env = env.replace(f"LITELLM_KEY={SECRETS['LITELLM_KEY']}", "LITELLM_KEY=REPLACE_ME")
    env = env.replace("SLACK_DM_USER=U123\n", "")
    (deploy / "jingles.env").write_text(env)
    proc = _run(deploy)
    assert proc.returncode != 0
    assert "LITELLM_KEY" in proc.stderr and "SLACK_DM_USER" in proc.stderr
    assert "GITHUB_TOKEN" not in proc.stderr
    assert not (deploy / "generated").exists()
    for secret in SECRETS.values():
        assert secret not in proc.stdout + proc.stderr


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
    (controller, _) = docs[("Deployment", "jingles-controller")]["spec"]["template"]["spec"][
        "containers"
    ]
    assert controller["image"] == f"registry.test:5000/team/jingles@{DIGEST}"
    assert controller["imagePullPolicy"] == "IfNotPresent"
