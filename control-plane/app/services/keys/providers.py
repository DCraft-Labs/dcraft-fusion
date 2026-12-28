"""The key services that can hold a customer's key. Each one only wraps and unwraps 32 bytes: the customer's key never
leaves its service, and the wrapped bytes are of no use without it.

Written from the public API descriptions of AWS KMS, Azure Key Vault, Google Cloud KMS and HashiCorp Vault (transit).
Every address goes through ``app.utils.addresses``.
"""
from __future__ import annotations

import base64
import json
import re
import time
from dataclasses import dataclass
from typing import Any, Dict, Optional, Tuple
from urllib.parse import quote, urlsplit

import requests

from app.services.keys.countries import country_of
from app.services.keys.sealed import decode, encode
from app.utils import addresses
from app.utils.public_http import BlockedAddress

TIMEOUT = (5, 10)


class KeyProblem(Exception):
    """The text is safe to show."""


class Withdrawn(KeyProblem):
    """The key service answered that this key may not or cannot be used."""


class Unreachable(KeyProblem):
    """No answer, or one that says nothing about the key."""


class Invalid(KeyProblem):
    """What a person entered cannot be right."""


@dataclass(frozen=True)
class Place:
    provider: str
    region: Optional[str]
    proven: bool  # the address itself names the region

    @property
    def country(self) -> Optional[str]:
        return country_of(self.provider, self.region)


def _b64(raw: bytes) -> str:
    return base64.b64encode(raw).decode()


class Aws:
    LABEL, FIELDS = "AWS KMS", ("access_key_id", "secret_access_key", "role_arn")
    _ARN = re.compile(r"arn:aws(?:-[a-z-]+)?:kms:([a-z0-9-]+):(\d{12}):(key/[\w-]+|alias/[\w/-]+)\Z")
    _GONE = {"AccessDeniedException", "DisabledException", "NotFoundException", "KMSInvalidStateException", "InvalidCiphertextException",
             "IncorrectKeyException", "InvalidKeyUsageException", "UnrecognizedClientException", "InvalidSignatureException", "AccessDenied",
             "InvalidClientTokenId", "ExpiredTokenException"}

    def __init__(self, address: str, region: Optional[str], login: Dict[str, str], customer: str) -> None:
        found = self._ARN.match(address)
        if not found:
            raise Invalid("Enter the whole ARN of the key: arn:aws:kms:region:account:key/...")
        self.address, self.region, self.login, self.customer = address, found[1], login, customer
        if bool(login.get("access_key_id")) != bool(login.get("secret_access_key")) or not (login.get("access_key_id") or login.get("role_arn")):
            raise Invalid("Enter an access key with its secret, or the role that this product may take")

    def place(self) -> Place:
        return Place("aws_kms", self.region, True)

    def _client(self) -> Any:
        login = {"aws_access_key_id": self.login.get("access_key_id"), "aws_secret_access_key": self.login.get("secret_access_key")}
        if self.login.get("role_arn"):
            # The external ID is the customer's own ID: another customer who enters the same role gets nothing.
            got = addresses.aws_client("sts", region_name=self.region, **login).assume_role(
                RoleArn=self.login["role_arn"], RoleSessionName="dcraft-keys", ExternalId=self.customer, DurationSeconds=900)["Credentials"]
            login = {"aws_access_key_id": got["AccessKeyId"], "aws_secret_access_key": got["SecretAccessKey"], "aws_session_token": got["SessionToken"]}
        return addresses.aws_client("kms", region_name=self.region, **login)

    def _call(self, what: str, key: str, **args: Any) -> Dict[str, Any]:
        from botocore.exceptions import BotoCoreError, ClientError
        try:
            return getattr(self._client(), what)(KeyId=key, EncryptionContext={"dcraft-customer": self.customer}, **args)
        except ClientError as exc:
            code = exc.response.get("Error", {}).get("Code", "unknown error")
            raise (Withdrawn if code in self._GONE else Unreachable)(f"AWS KMS answered {code}") from None
        except BlockedAddress as exc:
            raise Invalid(str(exc)) from None
        except (BotoCoreError, OSError) as exc:
            raise Unreachable(f"AWS KMS cannot be reached ({type(exc).__name__})") from None

    def wrap(self, raw: bytes) -> Tuple[str, Optional[str]]:
        got = self._call("encrypt", self.address, Plaintext=raw)
        return _b64(got["CiphertextBlob"]), got.get("KeyId")

    def unwrap(self, wrapped: str, version: Optional[str]) -> bytes:
        return self._call("decrypt", version or self.address, CiphertextBlob=base64.b64decode(wrapped))["Plaintext"]


class _Rest:
    """Shared by the three services without a library."""

    LABEL = ""

    def _ask(self, method: str, url: str, *, gone: Tuple[int, ...] = (401, 403, 404), refused: str = "", **kw: Any) -> Dict[str, Any]:
        try:
            with addresses.guard_session(requests.Session()) as s:
                r = s.request(method, url, timeout=TIMEOUT, allow_redirects=False, **kw)
        except (BlockedAddress, requests.RequestException) as exc:
            blocked = _blocked(exc)
            if blocked:
                raise (Unreachable if blocked == addresses.NOT_FOUND else Invalid)(blocked) from None
            raise Unreachable(f"{self.LABEL} cannot be reached ({type(exc).__name__})") from None
        if r.status_code in gone or refused and r.status_code == 400 and re.search(refused, r.text):
            raise Withdrawn(f"{self.LABEL} answered {r.status_code}: the key may not or cannot be used")
        if r.status_code >= 300:
            raise Unreachable(f"{self.LABEL} answered {r.status_code}")
        try:
            found = r.json()
        except ValueError:
            found = None
        if not isinstance(found, dict):
            raise Unreachable(f"{self.LABEL} sent an answer that cannot be read")
        return found


def _blocked(exc: Optional[BaseException]) -> Optional[str]:
    for _ in range(6):
        if exc is None:
            return None
        if isinstance(exc, BlockedAddress):
            return str(exc)
        exc = exc.__cause__ or exc.__context__ or next((a for a in exc.args if isinstance(a, BaseException)), None)
    return None


def _part(got: Dict[str, Any], *path: str) -> str:
    value: Any = got
    for p in path:
        value = value.get(p) if isinstance(value, dict) else None
    if not isinstance(value, str) or not value:
        raise Unreachable("The key service sent an answer without the expected value")
    return value


class Azure(_Rest):
    LABEL, FIELDS = "Azure Key Vault", ("tenant_id", "client_id", "client_secret")
    _URL = re.compile(r"https://([a-z0-9-]{3,24})\.(vault\.azure\.net|vault\.azure\.cn|vault\.usgovcloudapi\.net|managedhsm\.azure\.net)/keys/([A-Za-z0-9-]{1,127})(?:/[0-9a-f]{32})?/?\Z")
    _LOGIN = {"vault.azure.cn": "https://login.chinacloudapi.cn", "vault.usgovcloudapi.net": "https://login.microsoftonline.us"}

    def __init__(self, address: str, region: Optional[str], login: Dict[str, str], customer: str) -> None:
        found = self._URL.match(address)
        if not found:
            raise Invalid("Enter the address of the key: https://name.vault.azure.net/keys/key-name")
        if not all(login.get(f) for f in self.FIELDS) or not re.fullmatch(r"[A-Za-z0-9.-]+", login["tenant_id"]):
            raise Invalid("Enter the tenant, the application (client) ID and its secret")
        if not region:
            raise Invalid("Enter the region of the vault. Its address does not say it")
        self.root, self.domain, self.key = f"https://{found[1]}.{found[2]}", found[2], found[3]
        self.region, self.login = region, login

    def place(self) -> Place:
        return Place("azure_kv", self.region, False)

    def _token(self) -> Dict[str, str]:
        at = self._LOGIN.get(self.domain, "https://login.microsoftonline.com")
        got = self._ask("POST", f"{at}/{self.login['tenant_id']}/oauth2/v2.0/token", gone=(400, 401, 403), data={
            "grant_type": "client_credentials", "client_id": self.login["client_id"], "client_secret": self.login["client_secret"],
            "scope": f"https://{self.domain}/.default"})
        return {"Authorization": f"Bearer {_part(got, 'access_token')}"}

    def wrap(self, raw: bytes) -> Tuple[str, Optional[str]]:
        head = self._token()
        newest = _part(self._ask("GET", f"{self.root}/keys/{self.key}?api-version=7.4", headers=head), "key", "kid")
        got = self._ask("POST", self._version(newest) + "/wrapkey?api-version=7.4", headers=head, json={"alg": "RSA-OAEP-256", "value": encode(raw)})
        return _part(got, "value"), _part(got, "kid")

    def unwrap(self, wrapped: str, version: Optional[str]) -> bytes:
        got = self._ask("POST", self._version(version or "") + "/unwrapkey?api-version=7.4", headers=self._token(),
                        json={"alg": "RSA-OAEP-256", "value": wrapped})
        return decode(_part(got, "value"))

    def _version(self, kid: str) -> str:
        """The login must only ever go to this vault and this key."""
        name = kid.rsplit("/", 1)[-1]
        if kid != f"{self.root}/keys/{self.key}/{name}" or not re.fullmatch(r"[0-9a-f]{32}", name):
            raise Unreachable("Azure Key Vault named a version of another key")
        return kid


class Google(_Rest):
    LABEL, FIELDS = "Google Cloud KMS", ("service_account_json",)
    _NAME = re.compile(r"projects/[\w:.-]+/locations/([a-z0-9-]+)/keyRings/[\w-]+/cryptoKeys/[\w-]+\Z")
    KMS, TOKEN = "https://cloudkms.googleapis.com/v1/", "https://oauth2.googleapis.com/token"

    def __init__(self, address: str, region: Optional[str], login: Dict[str, str], customer: str) -> None:
        found = self._NAME.match(address)
        if not found:
            raise Invalid("Enter the resource name of the key: projects/.../locations/.../keyRings/.../cryptoKeys/...")
        self.address, self.region, self.customer = address, found[1], customer
        try:
            account = json.loads(login.get("service_account_json") or "")
            self.mail, self.private = str(account["client_email"]), str(account["private_key"])
        except (ValueError, KeyError, TypeError):
            raise Invalid("Enter the key file of a service account, as JSON") from None

    def place(self) -> Place:
        return Place("gcp_kms", self.region, True)

    def _token(self) -> Dict[str, str]:
        from jose import JOSEError, jwt
        at = int(time.time())
        try:
            asked = jwt.encode({"iss": self.mail, "scope": "https://www.googleapis.com/auth/cloudkms", "aud": self.TOKEN, "iat": at, "exp": at + 600},
                               self.private, algorithm="RS256")
        except (JOSEError, ValueError):
            raise Invalid("The private key in the file of the service account cannot be read") from None
        got = self._ask("POST", self.TOKEN, gone=(400, 401, 403), data={"grant_type": "urn:ietf:params:oauth:grant-type:jwt-bearer", "assertion": asked})
        return {"Authorization": f"Bearer {_part(got, 'access_token')}"}

    def _call(self, what: str, body: Dict[str, str]) -> Dict[str, Any]:
        return self._ask("POST", f"{self.KMS}{self.address}:{what}", headers=self._token(), refused="FAILED_PRECONDITION|INVALID_ARGUMENT",
                         json={**body, "additionalAuthenticatedData": _b64(self.customer.encode())})

    def wrap(self, raw: bytes) -> Tuple[str, Optional[str]]:
        got = self._call("encrypt", {"plaintext": _b64(raw)})
        return _part(got, "ciphertext"), _part(got, "name")

    def unwrap(self, wrapped: str, version: Optional[str]) -> bytes:
        return base64.b64decode(_part(self._call("decrypt", {"ciphertext": wrapped}), "plaintext"))


class Vault(_Rest):
    LABEL, FIELDS = "HashiCorp Vault", ("token", "role_id", "secret_id", "namespace")
    _PATH = re.compile(r"/v1/([\w./-]+)/keys/([\w.-]+)\Z")

    def __init__(self, address: str, region: Optional[str], login: Dict[str, str], customer: str) -> None:
        try:
            addresses.check_url(address)
        except BlockedAddress as exc:
            raise Invalid(str(exc)) from None
        parts = urlsplit(address)
        found = self._PATH.match(parts.path)
        if not found or ".." in parts.path or parts.username:
            raise Invalid("Enter the address of the key: https://vault.example.com:8200/v1/transit/keys/key-name")
        if parts.scheme != "https" and not addresses._allowed(parts.hostname or "", parts.port or 80):  # opened by the operator
            raise Invalid("The address must begin with https, because the data key travels to it")
        if not login.get("token") and not (login.get("role_id") and login.get("secret_id")):
            raise Invalid("Enter a token, or a role ID with its secret ID")
        if not region:
            raise Invalid("Enter the region where this Vault runs. Its address does not say it")
        self.root, self.mount, self.key = f"{parts.scheme}://{parts.netloc}/v1", found[1], found[2]
        self.region, self.login = region, login

    def place(self) -> Place:
        return Place("vault", self.region, False)

    def _head(self) -> Dict[str, str]:
        head = {"X-Vault-Request": "true"}
        if self.login.get("namespace"):
            head["X-Vault-Namespace"] = self.login["namespace"]
        token = self.login.get("token")
        if not token:
            got = self._ask("POST", f"{self.root}/auth/approle/login", headers=head, gone=(400, 401, 403),
                            json={"role_id": self.login["role_id"], "secret_id": self.login["secret_id"]})
            token = _part(got, "auth", "client_token")
        return {**head, "X-Vault-Token": token}

    def _call(self, what: str, body: Dict[str, str]) -> Dict[str, Any]:
        return self._ask("POST", f"{self.root}/{self.mount}/{what}/{quote(self.key)}", headers=self._head(), json=body,
                         refused="encryption key not found|disallowed by policy|no handler|deleted")

    def wrap(self, raw: bytes) -> Tuple[str, Optional[str]]:
        got = _part(self._call("encrypt", {"plaintext": _b64(raw)}), "data", "ciphertext")
        return got, got.split(":")[1] if got.count(":") >= 2 else None

    def unwrap(self, wrapped: str, version: Optional[str]) -> bytes:
        return base64.b64decode(_part(self._call("decrypt", {"ciphertext": wrapped}), "data", "plaintext"))


PROVIDERS = {"aws_kms": Aws, "azure_kv": Azure, "gcp_kms": Google, "vault": Vault}


def provider(kind: str, address: str, region: Optional[str], login: Dict[str, str], customer: str) -> Any:
    if kind not in PROVIDERS:
        raise Invalid("Choose AWS KMS, Azure Key Vault, Google Cloud KMS or HashiCorp Vault")
    return PROVIDERS[kind](address.strip(), (region or "").strip() or None, {k: str(v).strip() for k, v in login.items() if v}, customer)
