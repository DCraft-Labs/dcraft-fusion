"""Prompts and answers of models, through the real agentgateway, with a made-up model behind it.

Needs Docker with the pinned agentgateway image; without it these tests are skipped.
"""
import base64
import json
import re
import signal
import subprocess
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import httpx
import pytest

from app.config import settings

FOLDER = Path(__file__).resolve().parents[3] / "gateway" / "agentgateway"
IMAGE = re.search(r"image: (\S*agentgateway\S+)", (FOLDER / "compose.yaml").read_text())[1]
NAME = "access-model-gateway"
MAIL = "ana.b@example.com"
present = subprocess.run(["docker", "image", "inspect", IMAGE], capture_output=True).returncode == 0
pytestmark = pytest.mark.skipif(not present, reason="the agentgateway image is not here")


class Model(BaseHTTPRequestHandler):
    """Remembers what reached it and answers with the text that the test chose."""

    seen, answer, pieces = [], "fine", None

    def log_message(self, *_):
        pass

    def do_POST(self):
        raw = self.rfile.read(int(self.headers["content-length"])).decode()
        body = json.loads(raw)
        Model.seen.append({"path": self.path, "authorization": self.headers.get("authorization"), "body": body, "raw": raw})
        if self.path.endswith("/embeddings"):
            return self.send("application/json", json.dumps({"object": "list", "model": "m", "data": [
                {"object": "embedding", "index": 0, "embedding": [0.1]}], "usage": {"prompt_tokens": 1, "total_tokens": 1}}))
        if body.get("stream"):
            events = [{"id": "1", "object": "chat.completion.chunk", "created": 1, "model": "m",
                       "choices": [{"index": 0, "delta": {"content": p}, "finish_reason": None}]} for p in Model.pieces]
            return self.send("text/event-stream", "".join(f"data: {json.dumps(e)}\n\n" for e in events) + "data: [DONE]\n\n")
        self.send("application/json", json.dumps({
            "id": "1", "object": "chat.completion", "created": 1, "model": "m", "usage": {"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2},
            "choices": [{"index": 0, "finish_reason": "stop", "message": {"role": "assistant", "content": Model.answer}}]}))

    def send(self, kind, text):
        self.send_response(200)
        self.send_header("content-type", kind)
        self.send_header("content-length", str(len(text.encode())))
        self.end_headers()
        self.wfile.write(text.encode())


def address_of_this_computer():
    """As containers see it. The gateway asks a name server itself, which does not know Docker's name for it."""
    subprocess.run(["docker", "rm", "-f", NAME], capture_output=True)
    try:
        subprocess.run(["docker", "run", "--name", NAME, "--add-host", "outside:host-gateway", IMAGE, "--version"], check=True, capture_output=True)
        packed = subprocess.run(["docker", "cp", f"{NAME}:/etc/hosts", "-"], check=True, capture_output=True).stdout
        return re.search(rb"(\S+)\s+outside", packed)[1].decode()
    finally:
        subprocess.run(["docker", "rm", "-f", NAME], capture_output=True)


@pytest.fixture(scope="module")
def key():
    from cryptography.hazmat.primitives.asymmetric import rsa

    return rsa.generate_private_key(public_exponent=65537, key_size=2048)


@pytest.fixture(scope="module", params=["http", "https"])
def gateway(request, server, key, tmp_path_factory):
    numbers = key.public_key().public_numbers()
    number = lambda n: base64.urlsafe_b64encode(n.to_bytes((n.bit_length() + 7) // 8, "big")).rstrip(b"=").decode()  # noqa: E731
    folder, host = tmp_path_factory.mktemp("gateway"), address_of_this_computer()
    (folder / "keys.json").write_text(json.dumps({"keys": [{"kty": "RSA", "kid": "k", "alg": "RS256", "use": "sig", "n": number(numbers.n), "e": number(numbers.e)}]}))
    model = type("Server", (ThreadingHTTPServer,), {"request_queue_size": 128})(("0.0.0.0", 0), Model)
    threading.Thread(target=model.serve_forever, daemon=True).start()
    policyd = settings.POLICYD_URL.rsplit(":", 1)[1]
    # The file as it is shipped. Only addresses differ here.
    text = (FOLDER / "models.yaml").read_text().replace("policyd:8181", f"{host}:{policyd}").replace('url: "$OIDC_JWKS_URL"', "file: /k/keys.json")
    if request.param == "https":  # the change the README describes
        from app.main import app

        policyd, cert = app.state.policyd_tls
        (folder / "ca.pem").write_bytes(cert.read_bytes())
        text = re.sub(r"^( *)backendAuth:\n(.*\n){2}", r"\g<0>\1backendTLS:\n\1  root: /k/ca.pem\n\1  hostname: policyd\n",
                      text.replace(settings.POLICYD_URL.rsplit(":", 1)[1], str(policyd)), flags=re.M)
        assert text.count("backendTLS:") == 3  # prompts, answers and the tokens that were used
    (folder / "models.yaml").write_text(text)
    env = {"MODEL_NAME": "gpt-test", "MODEL_URL": f"http://{host}:{model.server_port}/v1", "MODEL_API_KEY": "provider-key",
           "OIDC_ISSUER": "https://id.example.com", "OIDC_AUDIENCE": "lake", "POLICYD_TOKEN": "test-token"}
    subprocess.run(["docker", "run", "-d", "--name", NAME, "-p", "127.0.0.1::3000", "-v", f"{folder}:/k:ro",
                    *(x for k, v in env.items() for x in ("-e", f"{k}={v}")), IMAGE, "-f", "/k/models.yaml"], check=True, capture_output=True)
    try:
        port = subprocess.run(["docker", "port", NAME, "3000"], check=True, capture_output=True, text=True).stdout.split(":")[-1].strip()
        base = f"http://127.0.0.1:{port}"
        for _ in range(100):
            try:
                if httpx.get(base + "/v1/models").status_code == 401:
                    break
            except httpx.HTTPError:
                time.sleep(0.1)
        else:
            raise AssertionError(subprocess.run(["docker", "logs", NAME], capture_output=True, text=True).stdout[-3000:])
        yield base
    finally:
        log = subprocess.run(["docker", "logs", NAME], capture_output=True, text=True)
        (folder / "gateway.log").write_text(log.stdout + log.stderr)
        subprocess.run(["docker", "rm", "-f", NAME], capture_output=True)
        model.shutdown()


@pytest.fixture
def ask(gateway, key, world):
    from cryptography.hazmat.primitives.serialization import Encoding, NoEncryption, PrivateFormat
    from jose import jwt

    pem = key.private_bytes(Encoding.PEM, PrivateFormat.PKCS8, NoEncryption()).decode()
    world.module("access")
    out = world.api.post("/platform/agents", json={"name": "bot", "external_subject": "bot"})
    assert out.status_code == 201, out.text
    world.settle()
    Model.seen, Model.answer = [], "fine"

    def send(body, path="/v1/chat/completions", method="POST", headers=None, timeout=30, content=None, **claims):
        token = jwt.encode({"iss": "https://id.example.com", "aud": "lake", "exp": time.time() + 60, "sub": "bot", **claims}, pem, "RS256", {"kid": "k"})
        return httpx.request(method, gateway + path, json=body, content=content, timeout=timeout, headers={"authorization": f"Bearer {token}", **(headers or {})})

    return send


def chat(*messages, **more):
    return {"model": "gpt-test", "messages": [m if isinstance(m, dict) else {"role": "user", "content": m} for m in messages], **more}


def hide(world, effect="mask", module="access", **rule):
    world.policy(module, {"effect": effect, "tags": ["personal"], **rule}, tools=["model/*"], tables=[])


def test_without_rules_nothing_changes(ask):
    out = ask(chat(f"write to {MAIL}"))
    assert out.status_code == 200 and out.json()["choices"][0]["message"]["content"] == "fine"
    assert Model.seen[0]["body"]["messages"] == [{"role": "user", "content": f"write to {MAIL}"}]
    assert Model.seen[0]["authorization"] == "Bearer provider-key"  # the caller's own token stays here


def test_personal_data_is_removed_everywhere_in_a_request(ask, world):
    hide(world)
    call = {"role": "assistant", "content": None, "tool_calls": [
        {"id": "1", "type": "function", "function": {"name": "find", "arguments": json.dumps({"mail": MAIL, "first_name": "Ana"})}}]}
    out = ask(chat({"role": "system", "content": f"boss: {MAIL}"}, {"role": "user", "content": [{"type": "text", "text": f"hi {MAIL}"}]}, call,
                   {"role": "tool", "tool_call_id": "1", "content": f"card 4111 1111 1111 1111 of {MAIL}"},
                   user=MAIL, tools=[{"type": "function", "function": {"name": "find", "description": f"ask {MAIL}", "parameters": {
                       "type": "object", "properties": {"image_url": {"type": "string"}}}}}]))
    assert out.status_code == 200, out.text
    got = json.dumps(Model.seen[0]["body"])
    assert "example.com" not in got and "4111" not in got and "Ana" not in got
    assert "boss: [removed]" in got and json.loads(Model.seen[0]["body"]["messages"][2]["tool_calls"][0]["function"]["arguments"])


def test_embeddings_are_checked_too(ask, world):
    hide(world)
    assert ask({"model": "gpt-test", "input": [f"about {MAIL}"]}, "/v1/embeddings").status_code == 200
    assert Model.seen[0]["body"]["input"] == ["about [removed]"]


def test_a_rule_can_refuse(ask, world):
    hide(world, "deny")
    out = ask(chat(f"write to {MAIL}"))
    assert out.status_code == 403 and "may not go to this model" in out.json()["error"]["message"] and MAIL not in out.text
    assert ask(chat("hello")).status_code == 200 and len(Model.seen) == 1


def test_a_model_can_be_forbidden(ask, world):
    world.policy("access", {"effect": "deny"}, tools=["model/gpt-*"], tables=[])
    assert ask(chat("hello")).status_code == 403 and Model.seen == []


def test_the_region_of_the_model(ask, world):
    world.module("residency", engines=[{"engine": "model:gpt-test", "region": "us-east-1"}, {"engine": "agent:bot", "region": "eu-west-1"}])
    world.policy("residency", {"allowed_regions": ["area:eea"]}, tools=["model/*"], tables=[])
    out = ask(chat(f"write to {MAIL}"))
    assert out.status_code == 403 and "us-east-1" in out.json()["error"]["message"] and Model.seen == []
    assert ask(chat("hello")).status_code == 200
    world.module("residency", engines=[{"engine": "model:gpt-test", "region": "eu-central-1"}, {"engine": "agent:bot", "region": "eu-west-1"}])
    assert ask(chat(f"write to {MAIL}")).status_code == 200


def test_a_residency_rule_that_masks(ask, world):
    world.module("residency", engines=[{"engine": "model:gpt-test", "region": "us-east-1"}, {"engine": "agent:bot", "region": "eu-west-1"}])
    world.policy("residency", {"allowed_regions": ["area:eea"], "effect": "mask"}, tools=["model/*"], tables=[])
    assert ask(chat(f"write to {MAIL}")).status_code == 200
    assert Model.seen[0]["body"]["messages"][0]["content"] == "write to [removed]"


def test_answers_are_cleaned(ask, world):
    Model.answer = f"Her address is {MAIL}."
    assert MAIL in ask(chat("who?")).text
    hide(world)
    out = ask(chat("who?"))
    assert out.status_code == 200 and out.json()["choices"][0]["message"]["content"] == "Her address is [removed]."


def test_an_answer_in_pieces_is_stopped(ask, world):
    Model.pieces = ["Her address ", "is ana", ".b@exam", "ple.com", " or so"]
    assert "ple.com" in ask(chat("who?", stream=True)).text
    hide(world)
    text = ask(chat("who?", stream=True)).text
    assert "ple.com" not in text and "ana" not in text and "error" in text
    Model.pieces = ["All ", "good"]
    assert "good" in ask(chat("who?", stream=True)).text


def test_what_cannot_be_checked_is_refused(ask, world):
    hide(world)
    picture = {"role": "user", "content": [{"type": "image_url", "image_url": {"url": "data:image/png;base64,QUJD"}}]}
    for body, path, method in [(chat(picture), "/v1/chat/completions", "POST"), ({"model": "gpt-test", "input": "x"}, "/v1/audio/speech", "POST"),
                               ({"model": "gpt-test", "prompt": MAIL}, "/v1/images/generations", "POST"), ([1], "/v1/chat/completions", "POST"),
                               ({"messages": []}, "/v1/chat/completions", "POST")]:
        assert ask(body, path, method).status_code == 403, path
    assert Model.seen == []


def test_who_is_calling(ask, world, gateway):
    world.policy("access", {"effect": "deny"}, tools=["other/*"], tables=[])
    assert httpx.post(gateway + "/v1/chat/completions", json=chat("x")).status_code == 401
    assert ask(chat("x"), sub="stranger").status_code == 403
    assert ask(chat("x"), sub="stranger", headers={"x-checked-request": "e30=", "x-user": "bot"}).status_code == 403
    assert ask(chat("x"), aud="else").status_code == 401
    assert ask(chat("x")).status_code == 200


def test_a_key_that_is_there_twice(ask, world):
    hide(world)
    twice = '{"model": "gpt-test", "user": "%s", "user": "u", "messages": [{"role": "user", "content": "x"}]}' % MAIL
    assert ask(None, content=twice).status_code == 200
    assert Model.seen[0]["body"]["user"] == "u"  # the made-up model keeps the last one, as Python does
    assert MAIL not in Model.seen[0]["raw"]


def test_a_long_prompt(ask, world):
    hide(world)
    out = ask(chat("word " * 300_000 + MAIL))
    assert out.status_code == 200 and Model.seen[0]["body"]["messages"][0]["content"].endswith("[removed]")


def test_without_policyd_nothing_goes_out(ask, policyd_process):
    policyd_process.send_signal(signal.SIGSTOP)
    timer = threading.Timer(3, lambda: policyd_process.send_signal(signal.SIGCONT))  # it must be back even if this hangs
    timer.start()
    try:
        try:
            assert ask(chat("x"), timeout=2).status_code >= 400
        except httpx.TimeoutException:
            pass
        assert Model.seen == []
    finally:
        policyd_process.send_signal(signal.SIGCONT)
        timer.cancel()
