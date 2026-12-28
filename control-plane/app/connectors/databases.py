"""SQL Server and Oracle."""
from typing import List

from app.connectors.spec import Connector, Field


def _poll() -> Field:
    return Field(key="poll_seconds", label="Seconds between looks for changes", kind="number", default=2,
                 help="A higher number costs the database less, and changes arrive later.")


def _ssh() -> List[Field]:
    on = {"ssh": True}
    return [
        Field(key="ssh", label="Connect through an SSH server", kind="switch", default=False, address=True,
              help="For a database that is only reachable from inside its own network."),
        Field(key="ssh_host", label="SSH server", required=True, address=True, show_if=on,
              help="A computer that this product can reach and that can reach the database."),
        Field(key="ssh_port", label="SSH port", kind="number", default=22, address=True, show_if=on),
        Field(key="ssh_username", label="SSH user name", required=True, show_if=on, help="A user on the SSH server, not in the database."),
        Field(key="ssh_auth", label="SSH login", kind="choice", choices=["Private key", "Password"], default="Private key", show_if=on,
              help="What the SSH server accepts for this user."),
        Field(key="ssh_private_key", label="SSH private key", kind="long_text", required=True, secret=True, show_if={**on, "ssh_auth": "Private key"},
              help="Ed25519, ECDSA or RSA, in PEM or OpenSSH format."),
        Field(key="ssh_passphrase", label="Passphrase of the key", secret=True, show_if={**on, "ssh_auth": "Private key"},
              help="Only when the private key has one."),
        Field(key="ssh_password", label="SSH password", required=True, secret=True, show_if={**on, "ssh_auth": "Password"}),
        Field(key="ssh_host_key", label="Key of the SSH server", kind="host_key", guards=True, required=True, show_if=on,
              help="It proves that this is the right server. Compare it with what the operator of the server tells you."),
    ]


CONNECTORS: List[Connector] = [
    Connector(
        connector_type="sqlserver", category="source", name="SQL Server", group="databases", live_changes=True,
        fields=[
            Field(key="host", label="Host", required=True, address=True, help="For Azure SQL: <server>.database.windows.net"),
            Field(key="port", label="Port", kind="number", address=True, help="1433 if you leave it empty and enter no instance."),
            Field(key="instance", label="Instance name", address=True,
                  help="Only for a named instance without a fixed port. The SQL Server Browser service must be reachable (UDP 1434)."),
            Field(key="database", label="Database", required=True, address=True,
                  help="The database that holds the tables. Add another source for another database."),
            Field(key="username", label="User name", required=True, help="A SQL Server login. Windows logins do not work here."),
            Field(key="password", label="Password", required=True, secret=True),
            Field(key="verify_certificate", label="Check the server's certificate", kind="switch", guards=True, default=True,
                  help="The connection is always encrypted. Switch this off only in a network you trust, for a server with a self-signed certificate."),
            Field(key="ca_certificate", label="CA certificate (PEM)", kind="long_text", guards=True,
                  help="Only if the certificate comes from your own certificate authority.", show_if={"verify_certificate": True}),
            *_ssh(),
            _poll(),
        ],
        needs=(
            "SQL Server 2016 or newer, or Azure SQL Database. SQL Server Agent must run (not on Azure). "
            "1. In the database, as a sysadmin: EXEC sys.sp_cdc_enable_db. "
            "2. For every table, as a db_owner: EXEC sys.sp_cdc_enable_table @source_schema = N'dbo', @source_name = N'<table>', @role_name = NULL, @supports_net_changes = 0 "
            "(the last part saves SQL Server an index that is not needed here; for a partitioned table also @allow_partition_switch = 0). "
            "3. For the login: CREATE USER [<login>] FOR LOGIN [<login>]; GRANT SELECT ON SCHEMA::cdc TO [<login>]; GRANT SELECT ON SCHEMA::dbo TO [<login>]. "
            "Every table needs a primary key, or a unique index whose columns are all NOT NULL. "
            "SQL Server keeps changes for 3 days by default. If this source is stopped for longer, it has to be loaded again; "
            "sys.sp_cdc_change_job @job_type = 'cleanup', @retention = <minutes> keeps them longer. "
            "A new column is only copied after a second capture instance was enabled for the table."
        ),
    ),
    Connector(
        connector_type="oracle", category="source", name="Oracle", group="databases", live_changes=True,
        fields=[
            Field(key="host", label="Host", required=True, address=True),
            Field(key="port", label="Port", kind="number", default=1521, address=True),
            Field(key="service_name", label="Service name", required=True, address=True,
                  help="In a container database the service of the root (CDB$ROOT), not of the pluggable database. As shown by: lsnrctl services"),
            Field(key="pdb", label="Pluggable database", address=True, help="Its name, if this is a container database. Otherwise leave it empty."),
            Field(key="username", label="User name", required=True, help="In a container database a common user, such as C##DCRAFT."),
            Field(key="password", label="Password", required=True, secret=True),
            Field(key="tls", label="Encrypt with TLS", kind="switch", guards=True, default=False,
                  help="Oracle's listener needs a TCPS port for this, often 2484. Without it, rows cross the network unencrypted unless the server asks for Oracle's own encryption."),
            Field(key="verify_certificate", label="Check the server's certificate", kind="switch", guards=True, default=True, show_if={"tls": True},
                  help="Leave it on. Off, another computer could pretend to be the server and read the password."),
            Field(key="ca_certificate", label="CA certificate (PEM)", kind="long_text", guards=True,
                  help="Only if the certificate comes from your own certificate authority.", show_if={"tls": True}),
            *_ssh(),
            _poll(),
        ],
        needs=(
            "Oracle 12.1 or newer, the primary database, with a single instance (no RAC). No Oracle client is needed. "
            "1. As SYSDBA: the database runs in ARCHIVELOG mode, and ALTER DATABASE ADD SUPPLEMENTAL LOG DATA. "
            "2. For every table: ALTER TABLE <schema>.<table> ADD SUPPLEMENTAL LOG DATA (PRIMARY KEY) COLUMNS. "
            "3. For the login (in a container database in the root, each with CONTAINER=ALL): GRANT CREATE SESSION, SET CONTAINER, LOGMINING TO <login>; "
            "GRANT EXECUTE ON SYS.DBMS_LOGMNR TO <login>; GRANT SELECT ON each of SYS.V_$DATABASE, V_$THREAD, V_$LOG, V_$LOGFILE, V_$ARCHIVED_LOG, V_$TRANSACTION, "
            "V_$LOGMNR_CONTENTS TO <login>; and GRANT SELECT, FLASHBACK ON <schema>.<table> TO <login> for every table. "
            "Every table needs a primary key, or a unique index whose columns are all NOT NULL. Table and column names may have at most 30 bytes. "
            "Archived logs must stay on the server's disk for as long as this source may be stopped, and for as long as the longest transaction runs. "
            "Several quick changes of one row can arrive as one: rows are copied as they are when the change is read."
        ),
    ),
]
