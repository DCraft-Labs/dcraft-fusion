"""Key services for tests, written from the public API descriptions of their makers. The cryptography is real, so a wrong
key, a wrong context or a changed value fails here as it does there."""
import base64
import json
import re
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Thread
from types import SimpleNamespace

from cryptography.exceptions import InvalidTag
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding, rsa
from cryptography.hazmat.primitives.ciphers.aead import AESGCM

ARN = "arn:aws:kms:ap-south-1:111122223333:key/11111111-2222-3333-4444-555555555555"
AZURE = "https://customer.vault.azure.net/keys/dcraft"
GOOGLE = "projects/p/locations/asia-south1/keyRings/r/cryptoKeys/k"
AWS_LOGIN = {"access_key_id": "id-for-tests", "secret_access_key": "not-a-real-secret"}


class Service:
    """Versions of one key, and what its owner did with it."""

    def __init__(self):
        self.versions, self.off, self.down = [AESGCM(AESGCM.generate_key(256))], False, False
        self.calls = []

    def rotate(self):
        self.versions.append(AESGCM(AESGCM.generate_key(256)))

    def lock(self, plain, about=b""):
        return bytes([len(self.versions) - 1]) + b"n" * 12 + self.versions[-1].encrypt(b"n" * 12, plain, about)

    def unlock(self, raw, about=b""):
        return self.versions[raw[0]].decrypt(raw[1:13], raw[13:], about)


class Aws(Service):
    """Takes the place of ``addresses.aws_client``."""

    def __call__(self, service, **options):
        from botocore.exceptions import ClientError, EndpointConnectionError
        self.calls.append((service, options.get("region_name")))

        def refuse(code):
            raise ClientError({"Error": {"Code": code, "Message": "x"}}, service)

        def ready():
            if self.down:
                raise EndpointConnectionError(endpoint_url="https://kms.ap-south-1.amazonaws.com")
            if self.off:
                refuse("DisabledException")

        def about(context):
            return json.dumps(context, sort_keys=True).encode()

        def encrypt(KeyId, Plaintext, EncryptionContext):
            ready()
            return {"CiphertextBlob": self.lock(Plaintext, about(EncryptionContext)), "KeyId": ARN}

        def decrypt(KeyId, CiphertextBlob, EncryptionContext):
            ready()
            try:
                return {"Plaintext": self.unlock(CiphertextBlob, about(EncryptionContext)), "KeyId": ARN}
            except InvalidTag:
                refuse("InvalidCiphertextException")

        def assume_role(RoleArn, RoleSessionName, ExternalId, DurationSeconds):
            self.calls.append(("role", ExternalId))
            return {"Credentials": {"AccessKeyId": "a", "SecretAccessKey": "b", "SessionToken": "c"}}

        return SimpleNamespace(encrypt=encrypt, decrypt=decrypt, assume_role=assume_role)


def _b64(raw):
    return base64.b64encode(raw).decode()


def _url64(raw):
    return base64.urlsafe_b64encode(raw).rstrip(b"=").decode()


def _un64(text):
    return base64.urlsafe_b64decode(text + "=" * (-len(text) % 4))


OAEP = padding.OAEP(padding.MGF1(hashes.SHA256()), hashes.SHA256(), None)


class Web(Service):
    """Azure Key Vault and Google Cloud KMS. ``request`` takes the place of ``requests.Session.request``."""

    def __init__(self):
        super().__init__()
        self.rsa = {"0" * 32: rsa.generate_private_key(65537, 2048)}
        self.account = rsa.generate_private_key(65537, 2048)

    def file(self):
        pem = self.account.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()).decode()
        return json.dumps({"type": "service_account", "client_email": "k@p.example", "private_key": pem})

    def request(self, _session, method, url, **kw):
        import requests
        if self.down:
            raise requests.ConnectionError("no route")
        self.calls.append((method, url))
        code, body = self._answer(method, url, kw.get("headers") or {}, kw.get("json") or {}, kw.get("data") or {})
        r = requests.Response()
        r.status_code, r._content = code, json.dumps(body).encode()
        return r

    def _answer(self, method, url, head, sent, form):
        if url.startswith("https://login.microsoftonline.com/"):
            return (200, {"access_token": "azure"}) if form["client_secret"] == "right" and form["scope"] == "https://vault.azure.net/.default" else (401, {})
        if url == "https://oauth2.googleapis.com/token":
            from jose import jwt
            pem = self.account.public_key().public_bytes(serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo).decode()
            jwt.decode(form["assertion"], pem, algorithms=["RS256"], audience=url)
            return 200, {"access_token": "google"}
        if self.off:
            return 403, {}
        if url.startswith(AZURE) and head.get("Authorization") == "Bearer azure":
            if method == "GET":
                return 200, {"key": {"kid": f"{AZURE}/{list(self.rsa)[-1]}"}}
            version, what = re.fullmatch(re.escape(AZURE) + r"/([0-9a-f]{32})/(wrapkey|unwrapkey)\?api-version=7\.4", url).groups()
            raw, key = _un64(sent["value"]), self.rsa[version]
            return 200, {"kid": f"{AZURE}/{version}", "value": _url64(key.public_key().encrypt(raw, OAEP) if what == "wrapkey" else key.decrypt(raw, OAEP))}
        if url.startswith("https://cloudkms.googleapis.com/v1/" + GOOGLE) and head.get("Authorization") == "Bearer google":
            about = base64.b64decode(sent["additionalAuthenticatedData"])
            if url.endswith(":encrypt"):
                return 200, {"name": f"{GOOGLE}/cryptoKeyVersions/{len(self.versions)}", "ciphertext": _b64(self.lock(base64.b64decode(sent["plaintext"]), about))}
            try:
                return 200, {"plaintext": _b64(self.unlock(base64.b64decode(sent["ciphertext"]), about))}
            except InvalidTag:
                return 400, {"error": {"status": "INVALID_ARGUMENT"}}
        return 404, {}


class Vault(Service):
    """A real HTTP server with the three calls of the transit engine that are used."""

    def __init__(self):
        super().__init__()
        outer = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def do_POST(self):
                sent = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                code, body = outer.answer(self.path, self.headers, sent)
                self.send_response(code)
                self.end_headers()
                self.wfile.write(json.dumps(body).encode())

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        Thread(target=self.server.serve_forever, daemon=True).start()
        self.address = f"http://127.0.0.1:{self.server.server_port}/v1/transit/keys/dcraft"

    def answer(self, path, head, sent):
        if path == "/v1/auth/approle/login":
            return (200, {"auth": {"client_token": "t"}}) if sent == {"role_id": "r", "secret_id": "s"} else (400, {"errors": ["invalid role or secret ID"]})
        if head.get("X-Vault-Token") != "t" or self.off:
            return 403, {"errors": ["permission denied"]}
        if path == "/v1/transit/encrypt/dcraft":
            return 200, {"data": {"ciphertext": f"vault:v{len(self.versions)}:{_b64(self.lock(base64.b64decode(sent['plaintext'])))}"}}
        if path == "/v1/transit/decrypt/dcraft":
            return 200, {"data": {"plaintext": _b64(self.unlock(base64.b64decode(sent["ciphertext"].split(":")[2])))}}
        return 404, {"errors": []}


__all__ = ["ARN", "AWS_LOGIN", "AZURE", "GOOGLE", "Aws", "Vault", "Web"]
