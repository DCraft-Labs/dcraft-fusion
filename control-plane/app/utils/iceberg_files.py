"""Files of lake tables for PyIceberg, as the connection test and the table checks need them.

PyIceberg's own ways to storage look names up by themselves and take whatever address, login or program the
catalog or the table names. Here every connection goes through ``addresses``, and the control plane's own cloud
identity is used only when the operator switched that on. Files are held in memory: they are metadata and one
test row, never a table's data.
"""
from __future__ import annotations

import io
from typing import Any, Dict, Tuple
from urllib.parse import urlsplit

from pyiceberg.io import FileIO, InputFile, OutputFile

from app.config import settings
from app.utils import addresses

NO_KEYS = "The destination has no keys for its storage, and the catalog gave none"
_S3 = ("s3", "s3a", "s3n")
# What another party may not decide: addresses, names of local files and programs.
_HOSTS = ("gcs.service.host", "gcs.endpoint", "adls.blob-storage-authority", "adls.dfs-storage-authority",
          "adls.blob-storage-scheme", "adls.dfs-storage-scheme", "adls.connection-string")
_AZURE = ("adls.account-key", "adls.sas-token", "adls.client-secret")


class LakeFiles(FileIO):
    def __init__(self, properties: Dict[str, Any] = {}):  # noqa: B006  the signature PyIceberg asks for
        super().__init__(dict(properties))
        self._s3: Any = None
        self._other: Dict[str, FileIO] = {}

    def new_input(self, location: str) -> Any:
        return S3Object(self, location) if _scheme(location) in _S3 else self._elsewhere(location).new_input(location)

    def new_output(self, location: str) -> Any:
        return S3Object(self, location) if _scheme(location) in _S3 else self._elsewhere(location).new_output(location)

    def delete(self, location: Any) -> None:
        path = location if isinstance(location, str) else location.location
        if _scheme(path) not in _S3:
            return self._elsewhere(path).delete(path)
        bucket, key = _place(path)
        self.s3.delete_object(Bucket=bucket, Key=key)

    @property
    def s3(self) -> Any:
        if self._s3 is None:
            self._s3 = s3_client(self.properties)
        return self._s3

    def _elsewhere(self, location: str) -> FileIO:
        """Google and Azure storage: always at Google's and Microsoft's own addresses."""
        from pyiceberg.io.pyarrow import PyArrowFileIO

        scheme = _scheme(location)
        if scheme == "gs":
            keys = bool(self.properties.get("gcs.oauth2.token"))
        elif scheme in ("abfs", "abfss", "wasb", "wasbs"):
            keys = any(self.properties.get(k) for k in _AZURE)
        else:
            raise addresses.BlockedAddress("The table's files are not in a storage that can be used here")
        if not keys and not settings.LAKE_OWN_IDENTITY:
            raise addresses.BlockedAddress(NO_KEYS)
        if scheme not in self._other:
            self._other[scheme] = PyArrowFileIO({k: v for k, v in self.properties.items() if k not in _HOSTS})
        return self._other[scheme]


class S3Object(InputFile, OutputFile):
    def __init__(self, files: LakeFiles, location: str):
        super().__init__(location)
        self._files = files
        self._bucket, self._key = _place(location)

    def __len__(self) -> int:
        return int(self._head()["ContentLength"])

    def exists(self) -> bool:
        try:
            self._head()
        except FileNotFoundError:
            return False
        return True

    def _head(self) -> Dict[str, Any]:
        return self._ask(self._files.s3.head_object)

    def _ask(self, call: Any) -> Dict[str, Any]:
        from botocore.exceptions import ClientError

        try:
            return call(Bucket=self._bucket, Key=self._key)
        except ClientError as exc:
            if exc.response.get("ResponseMetadata", {}).get("HTTPStatusCode") == 404:
                raise FileNotFoundError(self.location) from exc
            raise

    def open(self, seekable: bool = True) -> Any:
        return io.BytesIO(self._ask(self._files.s3.get_object)["Body"].read())

    def to_input_file(self) -> "S3Object":
        return self

    def create(self, overwrite: bool = False) -> Any:
        if not overwrite and self.exists():
            raise FileExistsError(self.location)
        return _Upload(self._files.s3, self._bucket, self._key)


class _Upload(io.BytesIO):
    """Written when it is closed, unless what was to fill it failed."""

    def __init__(self, client: Any, bucket: str, key: str):
        super().__init__()
        self._put = lambda body: client.put_object(Bucket=bucket, Key=key, Body=body)
        self._failed = False

    def __exit__(self, kind: Any, *more: Any) -> None:
        self._failed = kind is not None
        self.close()

    def close(self) -> None:
        if not self.closed:
            body = self.getvalue()
            super().close()
            if not self._failed:
                self._put(body)


def _scheme(location: str) -> str:
    return urlsplit(location).scheme.lower()


def _place(location: str) -> Tuple[str, str]:
    bucket, _, key = location.split("://", 1)[1].partition("/")
    return bucket, key


def s3_client(p: Dict[str, Any]) -> Any:
    from botocore import UNSIGNED
    from botocore.config import Config

    signer, key = p.get("s3.signer"), p.get("s3.access-key-id") or p.get("client.access-key-id")
    if not (key or signer or settings.LAKE_OWN_IDENTITY):
        raise addresses.BlockedAddress(NO_KEYS)
    options: Dict[str, Any] = {"connect_timeout": float(p.get("s3.connect-timeout") or 10), "read_timeout": 30,
                               "retries": {"total_max_attempts": 3}, "max_pool_connections": 32}
    if p.get("s3.proxy-uri"):
        options["proxies"] = {"http": p["s3.proxy-uri"], "https": p["s3.proxy-uri"]}
    if str(p.get("s3.force-virtual-addressing")).lower() == "true":
        options["s3"] = {"addressing_style": "virtual"}
    elif p.get("s3.endpoint"):
        options["s3"] = {"addressing_style": "path"}
    if signer:
        options["signature_version"] = UNSIGNED
    client = addresses.aws_client(
        "s3", endpoint_url=p.get("s3.endpoint"), region_name=p.get("s3.region") or p.get("client.region") or "us-east-1",
        aws_access_key_id=key, aws_secret_access_key=p.get("s3.secret-access-key") or p.get("client.secret-access-key"),
        aws_session_token=p.get("s3.session-token") if p.get("s3.access-key-id") else p.get("client.session-token"),
        config=Config(**options))
    if signer:  # the catalog signs each request
        from pyiceberg.io.fsspec import S3V4RestSigner

        ask = S3V4RestSigner(p)
        addresses.guard_session(ask._session)
        client.meta.events.register_last("before-sign.s3", ask)
    return client
