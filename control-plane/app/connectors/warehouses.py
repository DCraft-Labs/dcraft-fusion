"""ClickHouse, Snowflake, BigQuery, Redshift, MotherDuck, Delta Lake and Microsoft Fabric."""
from typing import List

from app.connectors.spec import Connector, Field

CLICKHOUSE = Connector(
    connector_type="clickhouse",
    category="destination",
    name="ClickHouse",
    group="warehouses",
    erases_people=True,
    fields=[
        Field(key="host", label="Host", required=True, address=True),
        Field(key="port", label="Port", kind="number", address=True, help="Of the native protocol. Empty means 9440 with TLS and 9000 without."),
        Field(key="username", label="User name", required=True),
        Field(key="password", label="Password", secret=True),
        Field(key="tls", label="Use TLS", kind="switch", default=True, address=True, help="Encrypts what is sent. Off only inside your own network."),
        Field(key="tls_verify", label="Check the server's certificate", kind="switch", default=True, address=True, show_if={"tls": True},
              help="Leave it on. Off, another computer could pretend to be the server and read the password."),
        Field(key="ca_certificate", label="CA certificate", kind="long_text", guards=True, show_if={"tls": True},
              help="PEM. Only for certificates that are not public."),
    ],
    needs="ClickHouse 23.3 or newer, and a user who may create databases, tables and views, and insert, select, alter and truncate. "
          "Query the view with the name of the table: it is always right. The table that ends in __versions also holds old and deleted rows. "
          "A cluster of your own needs a database with the Replicated engine. "
          "When a person is erased, the row's values are gone when the erasure is reported. ClickHouse deletes the old files some minutes later. "
          "The key of the row stays as a delete mark, and backups are not changed.",
)

SNOWFLAKE = Connector(
    connector_type="snowflake",
    category="destination",
    name="Snowflake",
    group="warehouses",
    erases_people=True,
    fields=[
        Field(key="account", label="Account", required=True, address=True, help="Such as myorg-myaccount, without .snowflakecomputing.com."),
        Field(key="username", label="User name", required=True),
        Field(key="private_key", label="Private key", kind="long_text", secret=True, required=True, help="RSA key in PEM, without a passphrase."),
        Field(key="role", label="Role", help="Empty uses the default role of the user."),
        Field(key="warehouse", label="Warehouse", required=True, help="The virtual warehouse that does the writing. It costs credits while it runs."),
        Field(key="database", label="Database", required=True, help="Must exist."),
        Field(key="capital_names", label="Names in capital letters", kind="switch", default=True,
              help="As Snowflake does it, so queries need no quotes. Do not change it later: new tables would be made."),
        Field(key="retention_days", label="Days of Time Travel", kind="number", default=1, help="0 to 90. More than 1 needs the Enterprise edition."),
        Field(key="transient", label="Tables without Fail-safe", kind="switch", default=False,
              help="Snowflake then keeps no copy for 7 more days. Time Travel can be 0 or 1 day."),
    ],
    needs="A user with a public key for key-pair sign-in, and a role that may use the warehouse and create schemas, tables and stages in the database. "
          "Every batch runs the warehouse, which costs credits. "
          "After a person is erased, their rows stay in Time Travel for the days set here, and then 7 more days in Fail-safe unless it is off. "
          "Nobody can shorten this for single rows.",
)

BIGQUERY = Connector(
    connector_type="bigquery",
    category="destination",
    name="BigQuery",
    group="warehouses",
    erases_people=True,
    fields=[
        Field(key="project", label="Project ID", required=True, address=True, help="The ID and not the name, such as my-project-123."),
        Field(key="location", label="Location", default="US", help="Where new datasets are made, such as EU or europe-west3."),
        Field(key="sign_in", label="Sign in with", kind="choice", choices=["service account key", "workload identity", "account of this service"],
              default="service account key", help="The last one uses the Google account that this installation itself runs with."),
        Field(key="service_account_key", label="Service account key", kind="long_text", secret=True, required=True,
              show_if={"sign_in": "service account key"}, help="The whole JSON file."),
        Field(key="workload_identity", label="Workload identity file", kind="long_text", secret=True, required=True,
              show_if={"sign_in": "workload identity"}, help="The JSON file that Google Cloud makes for the workload identity pool."),
        Field(key="time_travel_days", label="Days of time travel", kind="number", default=7, help="2 to 7. For new datasets."),
    ],
    needs="A service account with the roles BigQuery Data Editor and BigQuery Job User. "
          "Google charges for the bytes sent and for every query, which also merges the newest changes. "
          "Erasing a person and emptying a table read the whole column. "
          "After a person is erased, their rows can stay for up to 2 days in the write buffer, then for the days of time travel, "
          "and then 7 more days in fail-safe storage, which cannot be turned off.",
)

# The bucket in which a batch waits until the warehouse has read it.
_BATCHES = [
    Field(key="bucket", label="S3 bucket for batches", required=True, address=True, help="Must be in the same region. A file is deleted as soon as it was read."),
    Field(key="folder", label="Folder in the bucket", help="Empty means the top of the bucket."),
    Field(key="sign_in", label="Sign in to the bucket with", kind="choice", choices=["access key", "identity of this service"], default="access key",
          help="identity of this service: the AWS role that this installation itself runs with."),
    Field(key="access_key_id", label="Access key ID", required=True, show_if={"sign_in": "access key"},
          help="Of an IAM user that has only the rights this needs."),
    Field(key="secret_access_key", label="Secret access key", secret=True, required=True, show_if={"sign_in": "access key"},
          help="AWS shows it only once, when the access key is made."),
]
_BATCH_RIGHTS = ("The sign-in for the bucket may read, write, list and delete objects in the folder. Turn versioning off for this bucket, "
                 "or let old versions expire: otherwise a copy of every batch stays there. ")

REDSHIFT = Connector(
    connector_type="redshift",
    category="destination",
    name="Amazon Redshift",
    group="warehouses",
    erases_people=True,
    fields=[
        Field(key="host", label="Host", required=True, address=True, help="Of the cluster or the serverless workgroup, such as name.abc123.eu-central-1.redshift.amazonaws.com."),
        Field(key="port", label="Port", kind="number", default=5439, address=True),
        Field(key="database", label="Database", required=True, help="Must exist."),
        Field(key="username", label="User name", required=True),
        Field(key="password", label="Password", secret=True, required=True),
        Field(key="region", label="AWS region", required=True, address=True, help="Such as eu-central-1. Of Redshift and of the bucket."),
        *_BATCHES,
        Field(key="copy_role", label="Role that reads the bucket", default="default",
              help="ARN of an IAM role that is attached to Redshift, or default for its default role."),
    ],
    needs="A database user with the rights CREATE and TEMP in the database, and an IAM role attached to Redshift that may list the bucket and read its objects. "
          + _BATCH_RIGHTS +
          "All names are in small letters. A text of more than 65,535 bytes does not fit into Redshift: it is not cut, and the row is set aside for a person to decide. "
          "Texts that differ only in spaces at the end are the same key for Redshift. "
          "After a person is erased, their rows stay in the snapshots of Redshift until these are deleted, and on its disks until its next VACUUM DELETE.",
)

MOTHERDUCK = Connector(
    connector_type="motherduck",
    category="destination",
    name="MotherDuck",
    group="warehouses",
    erases_people=True,
    fields=[
        Field(key="region", label="Region", kind="choice", required=True, address=True, default="us-east-1",
              choices=["us-east-1", "us-west-2", "eu-central-1", "eu-west-1", "ap-northeast-1", "ap-southeast-2"],
              help="Of your MotherDuck organization, on AWS. Organizations on Azure are not supported yet."),
        Field(key="database", label="Database", required=True, address=True, help="Must exist, and be one that you own and not a share."),
        Field(key="token", label="Access token", secret=True, required=True, help="A read/write token. Writing stops when it expires."),
        *_BATCHES,
    ],
    needs="A secret that is stored in MotherDuck, with which it reads the bucket. Make it once in MotherDuck: "
          "CREATE SECRET IN MOTHERDUCK (TYPE s3, KEY_ID '...', SECRET '...', REGION '...', SCOPE 's3://bucket/folder'). "
          + _BATCH_RIGHTS +
          "A DuckDB file on a disk is not a destination: while a program writes it, no other program can open it. Use Delta Lake for that, which DuckDB reads. "
          "Every batch wakes a duckling, which MotherDuck charges for at least a minute. "
          "After a person is erased, their rows stay in the history of the database for the days set there (7 by default, 0 to 90 with the Business plan), "
          "and then up to 7 more days in fail-safe storage, which cannot be turned off.",
)

_S3 = {"storage": "Amazon S3 or compatible"}
_AZURE = {"storage": "Azure Blob Storage"}
_KEY = {"sign_in": "access key"}
_APP = {"sign_in": "app registration"}

DELTA = Connector(
    connector_type="delta",
    category="destination",
    name="Delta Lake",
    group="warehouses",
    erases_people=True,
    fields=[
        Field(key="storage", label="Storage", kind="choice", choices=["Amazon S3 or compatible", "Google Cloud Storage", "Azure Blob Storage"],
              default="Amazon S3 or compatible", address=True, help="Where the files of the tables are kept."),
        Field(key="bucket", label="Bucket or container", required=True, address=True, help="Must exist. Only its name, without s3:// or gs://."),
        Field(key="folder", label="Folder", help="Tables are in folder/schema/table. Empty means the top of the bucket."),
        Field(key="region", label="Region", default="us-east-1", show_if=_S3, help="The AWS region that the bucket is in."),
        Field(key="account", label="Storage account", required=True, address=True, show_if=_AZURE, help="Without .blob.core.windows.net."),
        Field(key="endpoint", label="Endpoint", address=True, help="Only for MinIO and clouds other than the public ones: https://minio.example.com:9000"),
        Field(key="sign_in", label="Sign in with", kind="choice", default="access key",
              choices=["access key", "service account key", "account key", "app registration", "identity of this service"],
              help="access key: S3. service account key: Google. account key and app registration: Azure. The last one: all."),
        Field(key="access_key_id", label="Access key ID", required=True, show_if=_KEY, help="Of an IAM user that has only the rights this needs."),
        Field(key="secret_access_key", label="Secret access key", secret=True, required=True, show_if=_KEY,
              help="AWS shows it only once, when the access key is made."),
        Field(key="session_token", label="Session token", secret=True, show_if=_KEY, help="Only for temporary keys. Writing stops when it expires."),
        Field(key="service_account_key", label="Service account key", kind="long_text", secret=True, required=True,
              show_if={"sign_in": "service account key"}, help="The whole JSON file."),
        Field(key="account_key", label="Account key", secret=True, required=True, show_if={"sign_in": "account key"},
              help="One of the two access keys of the storage account."),
        Field(key="tenant_id", label="Tenant ID", required=True, address=True, show_if=_APP,
              help="On the overview page of the app registration, as Directory (tenant) ID."),
        Field(key="client_id", label="Client ID", required=True, show_if=_APP,
              help="On the overview page of the app registration, as Application (client) ID."),
        Field(key="client_secret", label="Client secret", secret=True, required=True, show_if=_APP,
              help="Its value, not its ID. Microsoft shows it only once, when it is made."),
        Field(key="keep_days", label="Days to keep old files", kind="number", default=7,
              help="At least 1. For new tables. Queries that run longer than this can fail."),
        Field(key="seconds_between_versions", label="Seconds between two versions", kind="number", default=2,
              help="0 to 30, for small batches. More seconds make fewer files."),
    ],
    needs="Rights to read, write, list and delete objects in the folder. The storage must support conditional writes (If-None-Match), which the check tests. "
          "Readers must know deletion vectors, for example Spark with Delta 3, Databricks, DuckDB or Trino. "
          "Other programs may change the tables too, but only with conditional writes. "
          "After a person is erased, their rows stay in old files for the days set here and up to one day more, and are deleted only while this destination is in use. "
          "If the bucket keeps old versions of objects, they stay there as well.",
)

FABRIC = Connector(
    connector_type="fabric",
    category="destination",
    name="Microsoft Fabric",
    group="warehouses",
    erases_people=True,
    fields=[
        Field(key="workspace", label="Workspace", required=True, address=True, help="Its name or its ID."),
        Field(key="lakehouse", label="Lakehouse", required=True, address=True, help="Its name, or its ID if the workspace is given by ID. Must have schemas."),
        Field(key="region", label="Region of the capacity", address=True,
              help="Such as westeurope. The data then goes straight to this region. Empty uses the address for the whole world, and the data can pass through another region."),
        Field(key="sign_in", label="Sign in with", kind="choice", choices=["app registration", "identity of this service"], default="app registration",
              help="identity of this service: the Azure identity that this installation itself runs with."),
        Field(key="tenant_id", label="Tenant ID", required=True, address=True, show_if=_APP,
              help="On the overview page of the app registration, as Directory (tenant) ID."),
        Field(key="client_id", label="Client ID", required=True, show_if=_APP,
              help="On the overview page of the app registration, as Application (client) ID."),
        Field(key="client_secret", label="Client secret", secret=True, required=True, show_if=_APP,
              help="Its value, not its ID. Microsoft shows it only once, when it is made."),
        Field(key="keep_days", label="Days to keep old files", kind="number", default=7,
              help="At least 1. For new tables. Queries that run longer than this can fail."),
        Field(key="seconds_between_versions", label="Seconds between two versions", kind="number", default=2,
              help="0 to 30, for small batches. More seconds make fewer files."),
    ],
    needs="A lakehouse with schemas, and an app registration with the role Contributor in the workspace. An administrator of Fabric must allow service principals to use its APIs, "
          "and apps outside of Fabric to reach OneLake. "
          "The tables are Delta tables in OneLake: the SQL endpoint of the lakehouse, Power BI and Spark read them, and a Fabric warehouse can query them. This service does not write into a Fabric warehouse itself. "
          "Times without a time zone are stored as times in UTC, because the SQL endpoint does not show the other type. "
          "The SQL endpoint finds a new table or column a little later than it is written. "
          "After a person is erased, their rows stay in old files for the days set here and up to one day more, and are deleted only while this destination is in use. "
          "OneLake keeps deleted files for 7 more days, unless the workspace has another setting.",
)

CONNECTORS: List[Connector] = [CLICKHOUSE, SNOWFLAKE, BIGQUERY, REDSHIFT, MOTHERDUCK, DELTA, FABRIC]
