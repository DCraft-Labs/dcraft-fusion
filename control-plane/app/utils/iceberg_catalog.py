"""Opens a destination's catalog with PyIceberg, from the settings the Go lake writers use."""
from __future__ import annotations

import json
from datetime import timezone
from typing import Any, Dict

from app.config import settings
from app.services.platform.upkeep_catalogs import NO_IDENTITY, Unsupported, clean
from app.services.platform.upkeep_destinations import settings_from
from app.utils import addresses

_GOOGLE_SCOPE = "https://www.googleapis.com/auth/cloud-platform"


FILES = "app.utils.iceberg_files.LakeFiles"
# What a catalog may not decide with its answer: programs, local files, our identity, how requests are signed.
_OURS = ("py-io-impl", "auth", "ssl", "botocore_session", "s3.signer", "s3.profile-name", "s3.role-arn")
_OURS_BELOW = ("client.", "rest.sig", "glue.", "dynamodb.")


def load_catalog(config: Dict[str, Any]):
    s = settings_from(config)
    props = {**properties(s), "py-io-impl": FILES}
    if props["type"] == "sql":
        props["uri"] = pinned(props["uri"])
    return _classes()[props["type"]](s["name"], **props)


def _classes() -> Dict[str, Any]:
    """PyIceberg's catalogs with our address check in every connection. Imported late: PyIceberg is optional."""
    from pyiceberg.catalog import glue, rest, sql

    from app.utils.iceberg_files import LakeFiles

    class Files:
        def _load_file_io(self, properties: Dict[str, Any] = {}, location: Any = None) -> LakeFiles:  # noqa: B006
            own = self.properties  # type: ignore[attr-defined]
            return LakeFiles({**own, **{k: v for k, v in properties.items() if not _is_ours(k)}})

    class Rest(Files, rest.RestCatalog):
        def _config_headers(self, session: Any) -> None:  # the first thing PyIceberg does with a new session
            addresses.guard_session(session)
            super()._config_headers(session)

        def _create_session(self) -> Any:
            return addresses.guard_session(super()._create_session())  # signing brings an adapter of its own

        def _fetch_config(self) -> None:
            mine = dict(self.properties)
            super()._fetch_config()
            self.properties = {**{k: v for k, v in self.properties.items() if not _is_ours(k)},
                               **{k: v for k, v in mine.items() if _is_ours(k)}}

    class Glue(Files, glue.GlueCatalog):
        def __init__(self, name: str, **props: Any):
            client = addresses.aws_client(
                "glue", endpoint_url=props.get("glue.endpoint"), region_name=props.get("glue.region") or props.get("client.region"),
                aws_access_key_id=props.get("client.access-key-id"), aws_secret_access_key=props.get("client.secret-access-key"),
                aws_session_token=props.get("client.session-token"))
            if props.get("glue.id"):
                glue._register_glue_catalog_id_with_glue_client(client, props["glue.id"])
            super().__init__(name, client=client, **props)

    class Sql(Files, sql.SqlCatalog):
        pass

    return {"rest": Rest, "glue": Glue, "sql": Sql}


def _is_ours(key: str) -> bool:
    return key in _OURS or key.startswith(_OURS_BELOW)


def identity(config: Dict[str, Any]) -> Dict[str, str]:
    """AWS keys of a destination. A role is assumed here; no keys means the pod's own identity."""
    return {**_assume(settings_from(config)["aws"]), **_s3_keys(config)}


def _s3_keys(config: Dict[str, Any]) -> Dict[str, str]:
    if config.get("same_creds_for_catalog_and_s3") is not False:
        return {}
    return clean({"access_key_id": config.get("s3_access_key_id"),
                  "secret_access_key": config.get("s3_secret_access_key"),
                  "session_token": config.get("s3_session_token")})


def _assume(aws: Dict[str, str]) -> Dict[str, str]:
    keys = {k: aws[k] for k in ("access_key_id", "secret_access_key", "session_token") if aws.get(k)}
    region = aws.get("region") or "us-east-1"
    if aws.get("role_arn"):
        if not keys.get("access_key_id") and not settings.LAKE_OWN_IDENTITY:
            raise Unsupported(NO_IDENTITY)
        sts = addresses.aws_client("sts", region_name=region, aws_access_key_id=keys.get("access_key_id"),
                                   aws_secret_access_key=keys.get("secret_access_key"),
                                   aws_session_token=keys.get("session_token"))
        extra = {"ExternalId": aws["external_id"]} if aws.get("external_id") else {}
        got = sts.assume_role(RoleArn=aws["role_arn"], RoleSessionName=aws.get("role_session_name") or "dcraft-check",
                              DurationSeconds=900, **extra)["Credentials"]
        keys = {"access_key_id": got["AccessKeyId"], "secret_access_key": got["SecretAccessKey"],
                "session_token": got["SessionToken"]}
    return {"region": region, **keys}


def properties(s: Dict[str, Any]) -> Dict[str, Any]:
    """PyIceberg's names for the settings of the Go writers. Most are the same."""
    props: Dict[str, Any] = dict(s["properties"])
    if props.pop("s3.force-virtual-addressing", None) == "true":
        props["s3.force-virtual-addressing"] = "true"
    props.pop("s3.compat-mode", None)
    if s["warehouse"]:
        props["warehouse"] = s["warehouse"]
    keys = _assume(s["aws"]) if s["aws"] else {}
    if keys.get("access_key_id"):
        for name, value in (("access-key-id", keys["access_key_id"]), ("secret-access-key", keys["secret_access_key"]),
                            ("session-token", keys.get("session_token"))):
            if value:
                props[f"client.{name}"] = value
                props.setdefault(f"s3.{name}", value)
    elif (s["catalog"] == "glue" or props.get("rest.sigv4-enabled") == "true") and not settings.LAKE_OWN_IDENTITY:
        raise Unsupported(NO_IDENTITY)
    if keys and s["catalog"] != "unity":
        props.setdefault("client.region", keys["region"])
        props.setdefault("s3.region", keys["region"])
    if s["catalog"] == "nessie" and not props.get("s3.access-key-id") and s["own_storage"]:
        # Nessie signs each storage request. PyIceberg's default way to storage cannot ask for that.
        props.update({"s3.signer": "S3V4RestSigner", "py-io-impl": "pyiceberg.io.fsspec.FsspecFileIO",
                      "header.X-Iceberg-Access-Delegation": "vended-credentials,remote-signing"})
    if s["catalog"] == "glue":
        return {**props, "type": "glue"}
    if s["catalog"] == "sql":
        scheme, rest = s["uri"].split("://", 1)
        driver = "postgresql+psycopg2" if scheme.lower().startswith("postgres") else "mysql+pymysql"
        return {**props, "type": "sql", "uri": f"{driver}://{rest}"}
    if s["catalog"] == "biglake":
        props = _google(props)
    return {**props, "type": "rest", "uri": s["uri"]}


def pinned(uri: str) -> str:
    """The database driver looks names up itself, so it is given the address that was checked."""
    from sqlalchemy.engine import make_url

    at = make_url(uri)
    port = at.port or (5432 if at.drivername.startswith("postgres") else 3306)
    address = addresses.resolve(at.host or "", port)[0]
    if at.drivername.startswith("postgres"):  # the name is still used to check the certificate
        at = at.update_query_dict({"hostaddr": address})
    elif not any(k.startswith("ssl") for k in at.query):  # with a certificate, the name has to stay
        at = at.set(host=address)
    return at.render_as_string(hide_password=False)


def _google(props: Dict[str, Any]) -> Dict[str, Any]:
    """The check is over long before a token ends, so one is fetched and used for everything."""
    import google.auth
    from google.auth.transport.requests import Request
    from google.oauth2 import service_account

    key = props.pop("gcp.auth.credentials-json", None)
    props.pop("gcs.jsonkey", None)
    props.pop("rest.auth.type", None)
    if key:
        who = service_account.Credentials.from_service_account_info(json.loads(key), scopes=[_GOOGLE_SCOPE])
    else:
        who, _ = google.auth.default(scopes=[_GOOGLE_SCOPE])
    who.refresh(Request())
    expires = str(int(who.expiry.replace(tzinfo=timezone.utc).timestamp() * 1000)) if who.expiry else ""
    return {**props, **clean({"token": who.token, "gcs.oauth2.token": who.token,
                              "gcs.oauth2.token-expires-at": expires})}
