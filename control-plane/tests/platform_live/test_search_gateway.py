"""The search as a tool of agents, through the real agentgateway with the configuration file that is shipped.

Needs Docker with the pinned agentgateway image; without it this test is skipped.
"""
import os
import re
import subprocess
from pathlib import Path

import httpx
import pytest
import yaml

from tests.platform_live.conftest import _port, _wait
from tests.platform_live.test_search import pytestmark as needs, ready, stage  # noqa: F401

FOLDER = Path(__file__).resolve().parents[3] / "gateway" / "agentgateway"
IMAGE = re.search(r"image: (\S*agentgateway\S+)", (FOLDER / "compose.yaml").read_text())[1]
NAME = "vectors-gateway"
present = subprocess.run(["docker", "image", "inspect", IMAGE], capture_output=True).returncode == 0
pytestmark = [*(needs if isinstance(needs, list) else [needs]), pytest.mark.skipif(not present, reason="the agentgateway image is not here")]


def _docker(*args):
    return subprocess.run(["docker", *args], check=True, capture_output=True).stdout


def _this_computer():
    """As containers see it. The gateway asks a name server itself, which does not know Docker's name for it."""
    subprocess.run(["docker", "rm", "-f", NAME], capture_output=True)
    try:
        _docker("run", "--name", NAME, "--add-host", "outside:host-gateway", IMAGE, "--version")
        return re.search(rb"(\S+)\s+outside", _docker("cp", f"{NAME}:/etc/hosts", "-"))[1].decode()
    finally:
        subprocess.run(["docker", "rm", "-f", NAME], capture_output=True)


@pytest.fixture
def tool(ready, tmp_path):  # noqa: F811
    s, here, port, grpc = ready, _this_computer(), _port(), _port()
    s.run("policyd", POLICYD_TOKEN="test-token", LISTEN_ADDR=f"127.0.0.1:{port}", AGENTGATEWAY_ADDR=f"127.0.0.1:{grpc}", POLICY_REFRESH="200ms")
    _wait(lambda: httpx.get(f"http://127.0.0.1:{port}/readyz").status_code == 200, "the first load of the rules")
    conf = yaml.safe_load((FOLDER / "config.yaml").read_text())
    conf["mcp"]["targets"] = [{"name": "search", "mcp": {"host": f"http://{here}:{s.search_port}/mcp"}, "policies": {"backendAuth": {"passthrough": {}}}}]
    conf["mcp"]["policies"]["mcpGuardrails"]["processors"][0]["host"] = f"{here}:{grpc}"
    (tmp_path / "config.yaml").write_text(yaml.safe_dump(conf))
    env = {"OIDC_ISSUER": s.outside.url, "OIDC_AUDIENCE": "search", "OIDC_JWKS_URL": s.outside.url.replace("127.0.0.1", here) + "/keys",
           "MCP_PUBLIC_URL": "http://localhost/mcp", "POLICYD_TOKEN": "test-token"}
    _docker("run", "-d", "--name", NAME, "--memory", "256m", "-p", "127.0.0.1::3000", "-v", f"{tmp_path}/config.yaml:/k/config.yaml:ro",
            *(x for k, v in env.items() for x in ("-e", f"{k}={v}")), IMAGE, "-f", "/k/config.yaml")
    try:
        url = "http://127.0.0.1:" + _docker("port", NAME, "3000").decode().split(":")[-1].strip() + "/mcp"

        def call(email, method="tools/call", name="search_search", signed=True, **claims):
            """The answer as text: hits, a refusal of the gateway or a refusal of the search."""
            params = {"name": name, "arguments": {"collection": "handbook", "question": "plan"}} if method == "tools/call" else {}
            headers = {"Accept": "application/json, text/event-stream", "MCP-Protocol-Version": "2025-06-18"}
            if signed:
                headers["Authorization"] = "Bearer " + s.outside.token(email, **claims)
            out = httpx.post(url, json={"jsonrpc": "2.0", "id": 1, "method": method, "params": params}, headers=headers, timeout=20)
            return out.status_code, out.text

        def up():
            try:
                return call("ann@example.com", signed=False)[0] == 401
            except httpx.HTTPError:
                return False
        try:
            _wait(up, "the start of the gateway", 20)
        except AssertionError as exc:
            log = subprocess.run(["docker", "logs", NAME], capture_output=True, text=True)
            raise AssertionError(f"{exc}: {(log.stdout + log.stderr)[-2000:]}") from None
        yield s, call
    finally:
        subprocess.run(["docker", "rm", "-f", NAME], capture_output=True)


def test_an_agent_searches_through_the_gateway(tool):
    s, call = tool
    code, listed = call("ann@example.com", "tools/list")
    assert code == 200 and "search_search" in listed and "search_list_collections" in listed, listed
    code, found = call("ann@example.com")
    assert code == 200 and "Holiday plan" in found and "Salary plan" in found, (found, s.tail("policyd"), s.tail("search"))
    code, found = call("bob@example.com")
    assert code == 200 and "Holiday plan" in found and "Salary plan" not in found, found
    # An agent nobody registered gets nothing, also when it names a person.
    for more in ({}, {"act": {"sub": "unknown-bot"}}):
        _, found = call("eve@example.com" if not more else "ann@example.com", **more)
        assert "Holiday plan" not in found and "Salary plan" not in found, found
