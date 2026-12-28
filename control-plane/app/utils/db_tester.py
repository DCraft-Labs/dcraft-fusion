"""
Real database connection tester.

Returns a 3-tuple (success: bool, message: str, latency_ms: int | None).

Supported connector types: "postgresql", "mysql", "mongodb"

SSL and SSH are SEPARATE concerns:
  ssl_config  → TLS/SSL settings  (ssl_mode, ssl_ca, ssl_cert, ssl_key)
  ssh_config  → SSH jump/bastion  (tunnel_host, tunnel_port, tunnel_username,
                                   tunnel_auth_method, tunnel_password /
                                   tunnel_private_key, tunnel_passphrase)

Both can be active simultaneously: the SSH tunnel is opened first, then the
TLS handshake happens over the tunnelled connection.

For Spark JDBC compatibility the same ssl_mode strings are used:
  disable | allow | prefer | require | verify-ca | verify-full
"""

import time
from typing import Optional, Tuple

from app.utils import addresses, db_tls
from app.utils.ssh_tunnel import TunnelEnd, is_wanted, source_tunnel


ConnectionResult = Tuple[bool, str, Optional[int]]
SECONDS = 10


def pg_address(host: str, bind_host: str, bind_port: int) -> dict:
    """Arguments for psycopg2.connect: the addresses that were checked, or this end of a tunnel. The certificate
    has the name of the database server in both cases."""
    found = [str(bind_host)] if isinstance(bind_host, TunnelEnd) else addresses.resolve(host, bind_port)
    return {"host": ",".join([host] * len(found)), "hostaddr": ",".join(found), "port": bind_port}


def direct_address(host: str, port: int) -> dict:
    """The same where nothing else is known than where to connect to."""
    return pg_address(host, host, port)


# ============================================================================
# Per-database testers
# ============================================================================

def test_postgres_connection(
    host: str,
    port: int,
    database_name: str,
    username: str,
    password: str,
    ssl_enabled: bool = False,
    ssl_config: Optional[dict] = None,
    ssh_config: Optional[dict] = None,
) -> ConnectionResult:
    """Test PostgreSQL via psycopg2, optionally through SSH tunnel and/or TLS."""
    try:
        import psycopg2
    except ImportError:
        return False, "psycopg2-binary driver not installed", None

    t0 = time.monotonic()
    try:
        with source_tunnel(ssh_config, host, port) as (bind_host, bind_port), db_tls.postgres(ssl_enabled, ssl_config) as tls:
            psycopg2.connect(**pg_address(host, bind_host, bind_port), dbname=database_name, user=username, password=password,
                             connect_timeout=SECONDS, **tls).close()
        return True, "Connection successful", int((time.monotonic() - t0) * 1000)
    except Exception as exc:
        return False, f"PostgreSQL connection failed: {exc}", None


def test_mysql_connection(
    host: str,
    port: int,
    database_name: str,
    username: str,
    password: str,
    ssl_enabled: bool = False,
    ssl_config: Optional[dict] = None,
    ssh_config: Optional[dict] = None,
) -> ConnectionResult:
    """Test MySQL/MariaDB via PyMySQL, optionally through SSH tunnel and/or TLS."""
    try:
        import pymysql  # noqa: F401
    except ImportError:
        return False, "pymysql driver not installed", None

    t0 = time.monotonic()
    try:
        with source_tunnel(ssh_config, host, port) as (bind_host, bind_port):
            # Without the last two, a server that accepts and then says nothing would hold this thread for good.
            db_tls.mysql_connect(ssl_enabled, ssl_config, host=bind_host, port=bind_port, database=database_name, user=username, password=password,
                                 connect_timeout=SECONDS, read_timeout=SECONDS, write_timeout=SECONDS).close()
        return True, "Connection successful", int((time.monotonic() - t0) * 1000)
    except Exception as exc:
        return False, f"MySQL connection failed: {exc}", None


def test_mongodb_connection(
    host: str,
    port: int,
    database_name: str,
    username: Optional[str] = None,
    password: Optional[str] = None,
    ssl_enabled: bool = False,
    ssl_config: Optional[dict] = None,
    ssh_config: Optional[dict] = None,
    extra_config: Optional[dict] = None,
) -> ConnectionResult:
    """Test MongoDB via PyMongo, optionally through SSH tunnel and/or TLS."""
    from app.services.platform import mongo_options

    t0 = time.monotonic()
    try:
        with source_tunnel(ssh_config, host, port) as (bind_host, bind_port):
            with mongo_options.client(bind_host, bind_port, database_name, username, password, extra_config,
                                      is_wanted(ssh_config), ssl_enabled, ssl_config) as client:
                client[database_name].command("ping")
        return True, "Connection successful", int((time.monotonic() - t0) * 1000)
    except Exception as exc:
        return False, f"MongoDB connection failed: {exc}", None


def test_connection(
    connector_type: str,
    host: str,
    port: int,
    database_name: str,
    username: str,
    password: str,
    ssl_enabled: bool = False,
    ssl_config: Optional[dict] = None,
    ssh_config: Optional[dict] = None,
    extra_config: Optional[dict] = None,
) -> ConnectionResult:
    """
    Route to the correct DB tester.

    ssl_config : TLS settings  (ssl_mode, ssl_ca, ssl_cert, ssl_key)
    ssh_config : SSH jump host (tunnel_host, tunnel_port, tunnel_username, …)

    Backwards-compat: if ssh_config is None but ssl_config has a tunnel_host,
    ssl_config is interpreted as ssh_config (old single-blob format).
    """
    # backwards-compat shim
    if ssh_config is None and (ssl_config or {}).get("tunnel_host"):
        ssh_config = ssl_config
        ssl_config = {}

    ct = (connector_type or "").lower()
    if ct in ("postgresql", "postgres", "postgres-wal"):
        return test_postgres_connection(host, port, database_name, username, password,
                                        ssl_enabled, ssl_config, ssh_config)
    elif ct in ("mysql", "mysql-binlog", "mariadb"):
        return test_mysql_connection(host, port, database_name, username, password,
                                     ssl_enabled, ssl_config, ssh_config)
    elif ct in ("mongodb", "mongo"):
        return test_mongodb_connection(host, port, database_name, username, password,
                                       ssl_enabled, ssl_config, ssh_config, extra_config)
    else:
        return False, f"Unsupported connector type: {connector_type!r}", None
