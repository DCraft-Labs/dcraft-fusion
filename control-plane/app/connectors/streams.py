"""Kafka, Redpanda, Kinesis, MQTT and files in cloud storage and on SFTP servers."""
from typing import List

from app.connectors.spec import Connector, Field

_PASSWORD = {"sign_in": "user name and password"}

KAFKA = Connector(
    connector_type="kafka",
    category="source",
    name="Kafka / Redpanda",
    group="streams",
    live_changes=True,
    needs=(
        "A user with the rights Read and Describe on the topics, and on the consumer group if you enter one. "
        "Messages must stay in Kafka longer than this source may be stopped: if some are removed before they were read, it stops with an error. "
        "A message without a value deletes the row with its key. Topics without messages are offered only when their key fields are named "
        "or every message is a row."
    ),
    fields=[
        Field(key="brokers", label="Brokers", required=True, address=True, help="Host and port, separated by commas."),
        Field(key="tls", label="Use TLS", kind="switch", default=True, address=True, help="Encrypts what is sent. Off only inside your own network."),
        Field(key="tls_verify", label="Verify the certificate", kind="switch", default=True, address=True, show_if={"tls": True},
              help="Leave it on. Off, another computer could pretend to be the server and read the password."),
        Field(key="ca_certificate", label="CA certificate", kind="long_text", guards=True, help="PEM. Only when a private CA signed the brokers' certificates."),
        Field(key="client_certificate", label="Client certificate", kind="long_text", help="PEM. Only when the brokers ask for one."),
        Field(key="client_key", label="Client key", kind="long_text", secret=True, help="PEM, without a passphrase."),
        Field(key="sign_in", label="Sign in with", kind="choice", choices=["nothing", "user name and password"], default="nothing",
              help="What the brokers ask for."),
        Field(key="mechanism", label="Sign-in method", kind="choice", choices=["SCRAM-SHA-512", "SCRAM-SHA-256", "PLAIN"],
              default="SCRAM-SHA-512", show_if=_PASSWORD, help="Without TLS, PLAIN sends the password readable."),
        Field(key="username", label="User name", required=True, show_if=_PASSWORD),
        Field(key="password", label="Password", secret=True, required=True, show_if=_PASSWORD),
        Field(key="topics", label="Topics", help="Names separated by commas, * allowed. Empty offers every topic."),
        Field(key="start", label="Start with", kind="choice", choices=["all messages", "only new messages"], default="all messages",
              help="For the first start only. After that it goes on where it stopped."),
        Field(key="rows", label="Rows", kind="choice", choices=["one row per key", "one row per message"], default="one row per key",
              help="One row per key keeps the newest message of each message key. Topics without keys get one row per message."),
        Field(key="key_fields", label="Key fields", kind="long_text",
              help="Only when a field of the message is the key. One topic per line: orders: order_id, line_no"),
        Field(key="debezium", label="Read Debezium messages as row changes", kind="switch", default=True,
              help="Then an update or delete that Debezium reports changes the row. Off: every message is copied as it is."),
        Field(key="value_format", label="Messages are", kind="choice", choices=["automatic", "text"], default="automatic",
              help="Automatic reads JSON, and Avro, Protobuf and JSON with a schema registry."),
        Field(key="key_format", label="Message keys are", kind="choice", choices=["automatic", "text"], default="automatic",
              help="automatic recognises the format. text takes the key as it is written."),
        Field(key="registry_url", label="Schema registry", address=True, help="Such as https://registry.example.com:8081"),
        Field(key="registry_username", label="Registry user name", help="Only when the schema registry asks for a login."),
        Field(key="registry_password", label="Registry password", secret=True, help="Only when the schema registry asks for a login."),
        Field(key="group", label="Consumer group", help="Optional. Only shows the progress in Kafka tools. Use a name that no other program uses."),
        Field(key="leave_out", label="Messages to leave out", kind="long_text",
              help="Messages that cannot be read, as topic/partition/offset, one per line. The error names them."),
    ],
)

KINESIS = Connector(
    connector_type="kinesis",
    category="source",
    name="Amazon Kinesis Data Streams",
    group="streams",
    live_changes=True,
    needs=(
        "The rights kinesis:DescribeStreamSummary, ListShards, GetShardIterator and GetRecords on the streams, ListStreams for names "
        "with *, and kms:Decrypt when a KMS key encrypts them. A stream keeps records for its retention time, 24 hours unless changed: "
        "set it longer than this source may be stopped, or it stops with an error. Records that expire during the first load are not copied."
    ),
    fields=[
        Field(key="region", label="Region", required=True, address=True, help="Such as eu-central-1."),
        Field(key="endpoint", label="Endpoint", address=True, help="Only for a private endpoint in your VPC: https://..."),
        Field(key="sign_in", label="Sign in with", kind="choice", choices=["access key", "role of this service"], default="access key",
              help="role of this service: the AWS role that this installation itself runs with."),
        Field(key="access_key_id", label="Access key ID", required=True, show_if={"sign_in": "access key"},
              help="Of an IAM user that has only the rights this needs."),
        Field(key="secret_access_key", label="Secret access key", secret=True, required=True, show_if={"sign_in": "access key"},
              help="AWS shows it only once, when the access key is made."),
        Field(key="session_token", label="Session token", secret=True, show_if={"sign_in": "access key"},
              help="Only for temporary keys. The source stops when it expires."),
        Field(key="role_arn", label="Role to assume", address=True, help="Optional: arn:aws:iam::123456789012:role/reader"),
        Field(key="external_id", label="External ID", help="Only when the trust policy of the role asks for one."),
        Field(key="streams", label="Streams", help="Names separated by commas, * allowed. Empty offers every stream."),
        Field(key="start", label="Start with", kind="choice", choices=["all records", "only new records"], default="all records",
              help="For the first start only. After that it goes on where it stopped."),
        Field(key="rows", label="Rows", kind="choice", choices=["one row per record", "one row per partition key"], default="one row per record",
              help="One row per partition key keeps the newest record of each key. Use it only when the key names one thing."),
        Field(key="key_fields", label="Key fields", kind="long_text",
              help="When a field of the record is the key. One stream per line: orders: order_id. Send it as the partition key too, to keep its order."),
        Field(key="value_format", label="Records are", kind="choice", choices=["automatic", "text"], default="automatic",
              help="Automatic reads JSON. Records of the Kinesis Producer Library and gzip are unpacked."),
        Field(key="debezium", label="Read Debezium messages as row changes", kind="switch", default=True,
              help="Then an update or delete that Debezium reports changes the row. Off: every record is copied as it is."),
        Field(key="leave_out", label="Records to leave out", kind="long_text",
              help="Records that cannot be read, as stream/shard/sequence number, one per line. The error names them."),
    ],
)

MAINFRAME = "Mainframe (EBCDIC)"
_IS_MAINFRAME = {"format": MAINFRAME}
_COPYBOOK = [
    Field(key="copybooks", label="Copybooks", kind="long_text", required=True, show_if=_IS_MAINFRAME,
          help="For each table a line with its name, such as [orders], and below it the COBOL copybook of its records. "
               "After a change, load the source again."),
    Field(key="code_page", label="Code page", kind="choice", default="IBM037", show_if=_IS_MAINFRAME,
          choices=["IBM037", "IBM1140", "IBM273", "IBM1141", "IBM500", "IBM1148", "IBM1047"],
          help="037 and 1140: USA. 273 and 1141: Germany and Austria. 500 and 1148: international. 1047: Unix services."),
    Field(key="records", label="Records have", kind="choice", default="fixed length", show_if=_IS_MAINFRAME,
          choices=["fixed length", "variable length (RDW)", "variable length in blocks (BDW and RDW)"],
          help="RECFM F and FB are fixed, V and VB variable. Copy the files in binary, and variable ones with the option RDW."),
    Field(key="record_length", label="Length of a record", kind="number", show_if=_IS_MAINFRAME,
          help="LRECL. Only when it is more than the copybook describes."),
    Field(key="record_types", label="Record types", kind="long_text", show_if=_IS_MAINFRAME,
          help="When parts of a record have several meanings (REDEFINES): orders: ORDER-DETAIL when REC-TYPE = D, E. "
               "Without a rule every meaning is tried, and what cannot be right stays empty."),
]

# The same for all storages.
_FILES = [
    Field(key="tables", label="Tables", kind="long_text", required=True,
          help="One per line: orders = exports/orders/**/*.csv. * stops at a slash, ** does not."),
    Field(key="format", label="File format", kind="choice", choices=["by file name", "CSV", "JSON lines", "Parquet", "Avro", MAINFRAME],
          default="by file name", help="CSV, JSON lines and mainframe files may be packed with gzip. Avro means object container files."),
    *_COPYBOOK,
    Field(key="key_fields", label="Key fields", kind="long_text",
          help="One table per line: orders: order_id, line_no. Without them, file name and row number are the key."),
    Field(key="column_types", label="Column types", kind="long_text",
          help="CSV columns are text unless you give a type: orders: amount decimal(12,2), day date, pieces long"),
    Field(key="csv_header", label="First CSV line holds the column names", kind="switch", default=True,
          help="Off: the columns are called column_1, column_2 and so on."),
    Field(key="csv_delimiter", label="CSV separator", help="One character, or the word tab. Usually a comma."),
    Field(key="null_text", label="CSV text for no value", help=r"Such as NULL or \N"),
    Field(key="encoding", label="Text encoding", kind="choice", choices=["UTF-8", "windows-1252", "UTF-16"], default="UTF-8",
          help="Try windows-1252 when letters such as ä or é look wrong."),
    Field(key="every_seconds", label="Look for files every (seconds)", kind="number", default=300,
          help="Each look lists all files of the patterns. The storage charges one request per 1,000 files."),
    Field(key="leave_out", label="Files to leave out", kind="long_text", help="Full names, one per line."),
]
_BEHAVIOUR = (
    " A file that changes is read again. Rows it no longer has are deleted, unless you name key fields. "
    "Rows of a file that is removed from the storage stay."
)


def _settle(seconds: int) -> Field:
    return Field(key="settle_seconds", label="Wait until a file is unchanged for (seconds)", kind="number", default=seconds,
                 help="Raise it when a program writes a file in several steps.")


S3 = Connector(
    connector_type="files_s3",
    category="source",
    name="Files in Amazon S3 or MinIO",
    group="files",
    needs="The rights s3:ListBucket on the bucket and s3:GetObject on its files, and kms:Decrypt when a KMS key encrypts them." + _BEHAVIOUR,
    fields=[
        Field(key="bucket", label="Bucket", required=True, address=True, help="Only its name, without s3://."),
        Field(key="region", label="Region", default="us-east-1", help="The AWS region that the bucket is in."),
        Field(key="endpoint", label="Endpoint", address=True, help="Only for MinIO and other systems than AWS: https://minio.example.com:9000"),
        Field(key="sign_in", label="Sign in with", kind="choice", choices=["access key", "role of this service"], default="access key",
              help="role of this service: the AWS role that this installation itself runs with."),
        Field(key="access_key_id", label="Access key ID", required=True, show_if={"sign_in": "access key"},
              help="Of an IAM user that has only the rights this needs."),
        Field(key="secret_access_key", label="Secret access key", secret=True, required=True, show_if={"sign_in": "access key"},
              help="AWS shows it only once, when the access key is made."),
        Field(key="session_token", label="Session token", secret=True, show_if={"sign_in": "access key"},
              help="Only for temporary keys. The source stops when it expires."),
        Field(key="role_arn", label="Role to assume", address=True, help="Optional: arn:aws:iam::123456789012:role/reader"),
        Field(key="external_id", label="External ID", help="Only when the trust policy of the role asks for one."),
        *_FILES,
        _settle(0),
    ],
)

GCS = Connector(
    connector_type="files_gcs",
    category="source",
    name="Files in Google Cloud Storage",
    group="files",
    needs="The role Storage Object Viewer on the bucket (storage.objects.list and storage.objects.get)." + _BEHAVIOUR,
    fields=[
        Field(key="bucket", label="Bucket", required=True, address=True, help="Only its name, without gs://."),
        Field(key="sign_in", label="Sign in with", kind="choice", choices=["service account key", "workload identity of this service"],
              default="service account key", help="workload identity of this service: the Google account that this installation itself runs with."),
        Field(key="service_account_key", label="Service account key", kind="long_text", secret=True, required=True,
              show_if={"sign_in": "service account key"}, help="The whole JSON file."),
        *_FILES,
        _settle(0),
    ],
)

AZURE = Connector(
    connector_type="files_azure",
    category="source",
    name="Files in Azure Blob Storage",
    group="files",
    needs="An account key, or an identity with the role Storage Blob Data Reader on the container." + _BEHAVIOUR,
    fields=[
        Field(key="account", label="Storage account", required=True, address=True, help="Only its name, without .blob.core.windows.net."),
        Field(key="container", label="Container", required=True, address=True, help="The container in the storage account that holds the files."),
        Field(key="endpoint", label="Endpoint", address=True, help="Only for other clouds than the public one."),
        Field(key="sign_in", label="Sign in with", kind="choice", choices=["account key", "app registration", "workload identity of this service"],
              default="account key", help="workload identity of this service: the Azure identity that this installation itself runs with."),
        Field(key="account_key", label="Account key", secret=True, required=True, show_if={"sign_in": "account key"},
              help="One of the two access keys of the storage account."),
        Field(key="tenant_id", label="Tenant ID", required=True, show_if={"sign_in": "app registration"},
              help="On the overview page of the app registration, as Directory (tenant) ID."),
        Field(key="client_id", label="Client ID", required=True, show_if={"sign_in": "app registration"},
              help="On the overview page of the app registration, as Application (client) ID."),
        Field(key="client_secret", label="Client secret", secret=True, required=True, show_if={"sign_in": "app registration"},
              help="Its value, not its ID. Microsoft shows it only once, when it is made."),
        *_FILES,
        _settle(60),
    ],
)

SFTP = Connector(
    connector_type="files_sftp",
    category="source",
    name="Files on an SFTP server",
    group="files",
    needs="A user that may list the folder and read its files, and the key of the server, which you read and confirm here." + _BEHAVIOUR
          + " SFTP tells only the size of a file and the second it was written, so a file written again within that second at the same size is missed.",
    fields=[
        Field(key="host", label="Server", required=True, address=True, help="Name or address of the SFTP server, without sftp://."),
        Field(key="port", label="Port", kind="number", default=22, address=True),
        Field(key="username", label="User name", required=True),
        Field(key="sign_in", label="Sign in with", kind="choice", choices=["password", "private key"], default="password",
              help="What the SFTP server accepts for this user."),
        Field(key="password", label="Password", secret=True, required=True, show_if={"sign_in": "password"}),
        Field(key="private_key", label="Private key", kind="long_text", secret=True, required=True, show_if={"sign_in": "private key"},
              help="Ed25519, ECDSA or RSA, in PEM or OpenSSH format."),
        Field(key="key_passphrase", label="Passphrase of the key", secret=True, show_if={"sign_in": "private key"},
              help="Only when the private key has one."),
        Field(key="host_key", label="Key of the server", kind="host_key", guards=True, required=True,
              help="It proves that this is the right server. Compare it with what the operator of the server tells you."),
        Field(key="folder", label="Folder", help="Where the patterns below start. Empty: the folder the user lands in."),
        *_FILES,
        _settle(60),
    ],
)

MQTT = Connector(
    connector_type="mqtt",
    category="source",
    name="Sensors and machines (MQTT)",
    group="streams",
    live_changes=True,
    needs=(
        "A user of the broker that may subscribe to the topics. MQTT keeps no history: the first load holds only the retained messages, "
        "and so does a load after loading again. While this source is stopped, the broker keeps messages of quality 1 or 2 as long and as "
        "many as its settings allow; messages of quality 0 are lost. For many messages a second, raise the limit of unconfirmed messages "
        "on the broker (Mosquitto: max_inflight_messages). Machines that speak OPC UA are not read directly: use a gateway that publishes "
        "them to MQTT. Not supported: MQTT over WebSockets, shared subscriptions, and the step-by-step sign-in (AUTH) of MQTT 5."
    ),
    fields=[
        Field(key="host", label="Broker", required=True, address=True, help="Name or address of the MQTT broker, without mqtt://."),
        Field(key="tls", label="Use TLS", kind="switch", default=True, address=True, help="Encrypts what is sent. Off only inside your own network."),
        Field(key="port", label="Port", kind="number", address=True, help="Empty: 8883 with TLS, 1883 without."),
        Field(key="version", label="MQTT version", kind="choice", choices=["5", "3.1.1"], default="5",
              help="Choose 3.1.1 only for a broker that does not know version 5."),
        Field(key="ca_certificate", label="CA certificate", kind="long_text", guards=True, help="PEM. Only when a private CA signed the broker's certificate."),
        Field(key="client_certificate", label="Client certificate", kind="long_text", help="PEM. Only when the broker asks for one."),
        Field(key="client_key", label="Client key", kind="long_text", secret=True, help="PEM, without a passphrase."),
        Field(key="username", label="User name"),
        Field(key="password", label="Password", secret=True),
        Field(key="topics", label="Tables", kind="long_text", required=True,
              help="One table per line: temperatures = plant/{site}/temperature/{sensor}. {name} becomes a column, + is any one level, # all that follow."),
        Field(key="key_fields", label="Key fields", kind="long_text",
              help="For the newest value per thing: temperatures: site, sensor. Without them every message is a row of its own."),
        Field(key="time_fields", label="Time of measurement", kind="long_text",
              help="With key fields: temperatures: measured_at. A message older than the one stored for its key is then not applied."),
        Field(key="bad_messages", label="A message that cannot be read", kind="choice", choices=["stop", "warn and skip"], default="stop",
              help="stop loses nothing, but waits for a person. warn and skip goes on without the message."),
        Field(key="keep_hours", label="Hours the broker keeps messages", kind="number", default=24,
              help="MQTT 5: how long the broker waits while this source is stopped. MQTT 3.1.1 brokers decide this themselves."),
        Field(key="client_id", label="Client ID", help="Only when the broker allows fixed IDs. Never give two sources the same one."),
    ],
)

CONNECTORS: List[Connector] = [KAFKA, KINESIS, MQTT, S3, GCS, AZURE, SFTP]
