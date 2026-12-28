"""pgvector, Qdrant, OpenSearch, Elasticsearch and Pinecone.

All take the same settings for text, embeddings and rights; the shared code is in
``platform-go/internal/connect/vectors``.
"""
from typing import List, Optional

from app.connectors.spec import Connector, Field

# What platform-go/internal/access/personal can find inside a text, except names and addresses.
REPLACEABLE = ("email", "phone", "card", "iban", "aadhaar", "pan", "ssn", "nino", "passport", "birth_date")

WORD_FORMS = ("", "german", "english", "german and english")

_CONTENT = [
    Field(key="text_columns", label="Columns with text", kind="long_text", required=True,
          help="One line per table, such as files: title, body. A line without a table counts for all others."),
    Field(key="keep_columns", label="Columns to keep", kind="long_text",
          help="Same format. Kept beside each piece to filter by. Empty keeps every column that is not text."),
    Field(key="piece_size", label="Characters per piece", kind="number", default=1500,
          help="Between 100 and 20000. Must fit what the model can read at once."),
    Field(key="piece_overlap", label="Characters two pieces share", kind="number", default=200,
          help="The end of a piece is repeated at the start of the next one, so that a sentence between them is found too."),
    Field(key="replace_personal", label="Personal values to take out of the text",
          help=f"With commas between them: {', '.join(REPLACEABLE)}. Each becomes [removed] before the text is sent or stored. "
               "Names and postal addresses cannot be found this way. Texts that are already stored stay as they are until the tables are loaded again."),
    Field(key="hold_instructions", label="Hold back documents with hidden instructions", kind="switch", default=False,
          help="A document whose text seems to give orders to a language model is not stored until a person has looked at it, under AI search. "
               "It finds known ways of writing hidden orders; a text without a finding is not proven safe. "
               "What is stored already is checked when it changes or when the tables are loaded again."),
    Field(key="word_forms", label="Languages of the word forms", kind="choice", choices=list(WORD_FORMS), default="",
          help="With a language, a question with Rechnung also finds Rechnungen, and invoice finds invoiced. Empty: words only as they are written. "
               "Once documents are stored, change it under AI search on the page of this store."),
]

_EMBEDDINGS = [
    Field(key="embed_url", label="Embedding server", address=True, required=True,
          help="An OpenAI-compatible address, such as https://api.openai.com/v1. All text is sent there."),
    Field(key="embed_region", label="Region of the embedding server",
          help="Such as eu-central-1. The rules on data regions use it. Empty: it is looked up from the address where that is possible."),
    Field(key="embed_auth", label="How the key is sent", kind="choice", choices=["bearer", "api-key"], default="bearer",
          help="api-key is for Azure."),
    Field(key="embed_api_key", label="Key of the embedding server", secret=True, help="Leave empty for a local server without one."),
    Field(key="embed_model", label="Model", required=True, help="The name that the embedding server knows it by, such as text-embedding-3-small."),
    Field(key="embed_dimensions", label="Dimensions of the model", kind="number", required=True,
          help="How many numbers the model makes of a text, such as 1536. The description of the model says it."),
    Field(key="embed_send_dimensions", label="Ask the model for this many dimensions", kind="switch", default=False,
          help="Only for models that can shorten their embeddings."),
    Field(key="metric", label="Distance", kind="choice", choices=["cosine", "dot", "l2"], default="cosine",
          help="How the store compares two texts. cosine fits most models."),
    Field(key="embed_batch", label="Texts per request", kind="number", default=64, help="Lower it when the embedding server refuses large requests."),
    Field(key="embed_parallel", label="Requests at the same time", kind="number", default=4,
          help="From 1 to 32. More is faster, until the embedding server says that there are too many."),
    Field(key="embed_requests_per_minute", label="Most requests per minute", kind="number", default=0, help="0 means no limit."),
]

_TABLE = {"rights": "table"}
_RIGHTS = [
    Field(key="rights", label="Who may see a document", kind="choice", choices=["access", "table", "column", "everyone"], default="access",
          required=True, help="access: the business apps send it along (Google Drive, SharePoint, Jira, Salesforce, Confluence, ServiceNow, Box, Dropbox). Otherwise a table of yours, a column, or everyone."),
    Field(key="access_table", label="Table the app sends the rights in", default="access", required=True, show_if={"rights": "access"},
          help="Must be part of the same connection."),
    Field(key="principals_table", label="Table the app sends the people in", default="principals", required=True, show_if={"rights": "access"},
          help="Who belongs to which group. Add it to the same connection: our search needs it to know what a person may see."),
    Field(key="rights_table", label="Table with the rights", required=True, show_if=_TABLE,
          help="One row per document and person or group, in the same connection."),
    Field(key="rights_documents_table", label="Table with the documents", required=True, show_if=_TABLE,
          help="The table with the text that these rights are about."),
    Field(key="rights_document_columns", label="Columns with the document's key", required=True, show_if=_TABLE,
          help="In the table with the rights, in the order of the document's key. They must be part of its key."),
    Field(key="rights_grantee_column", label="Column with the person or group", required=True, show_if=_TABLE, help="In the table with the rights."),
    Field(key="rights_type_column", label="Column that says person, group or anyone", show_if=_TABLE,
          help="In the table with the rights. Leave it empty when there is no such column."),
    Field(key="rights_column", label="Column with the rights", required=True, show_if={"rights": "column"},
          help="A list, or names with commas between them."),
]

_CA = Field(key="ca_certificate", label="Your own certificate authority", kind="long_text", guards=True, help="PEM text. Only for certificates that are not public.")
_VERIFY = Field(key="verify_tls", label="Check the certificate of the store", kind="switch", guards=True, default=True,
                help="Leave it on. Off, another computer could pretend to be the server and read the password.")
_PLAIN = Field(key="allow_http", label="Allow addresses without encryption", kind="switch", guards=True, default=False,
               help="Text and keys can then be read on the way. Only inside your own network.")
_FILTER = Field(key="filter_columns", label="Columns that searches filter by", help="Separated by commas. They get an index.")

# Set by the page that changes the model (services/platform/search_model.py). While it is on, everything
# is written twice: with the settings above, and with these.
_ON = {"change_model": True}
_CHANGE = [
    Field(key="instructions_allowed", label="Texts that a person let through", kind="long_text", managed=True),  # services/platform/search_held.py
    Field(key="copy", label="Copy in use", managed=True),
    Field(key="change_model", label="The model is being changed", kind="switch", default=False, managed=True),
    Field(key="next_copy", label="Second copy", managed=True, show_if=_ON),  # empty: the first copy, after the switch
    Field(key="next_embed_url", label="Embedding server of the new model", address=True, required=True, managed=True, show_if=_ON),
    Field(key="next_embed_region", label="Region of the new embedding server", managed=True, show_if=_ON),
    Field(key="next_embed_auth", label="How the key of the new model is sent", kind="choice", choices=["bearer", "api-key"], default="bearer",
          managed=True, show_if=_ON),
    Field(key="next_embed_api_key", label="Key for the new model", secret=True, managed=True, show_if=_ON),
    Field(key="next_embed_model", label="New model", required=True, managed=True, show_if=_ON),
    Field(key="next_embed_dimensions", label="Dimensions of the new model", kind="number", required=True, managed=True, show_if=_ON),
    Field(key="next_embed_send_dimensions", label="Ask the new model for this many dimensions", kind="switch", default=False, managed=True, show_if=_ON),
    Field(key="next_metric", label="Distance for the new model", kind="choice", choices=["cosine", "dot", "l2"], default="cosine",
          managed=True, show_if=_ON),
    Field(key="next_piece_size", label="Characters per piece for the new model", kind="number", default=1500, managed=True, show_if=_ON),
    Field(key="next_piece_overlap", label="Characters two pieces share for the new model", kind="number", default=200, managed=True, show_if=_ON),
    Field(key="next_word_forms", label="Languages of the word forms in the second copy", kind="choice", choices=list(WORD_FORMS), default="",
          managed=True, show_if=_ON),
]

_NEEDS = ("The text of every document is sent to the embedding server you name, so it leaves your system unless that server is yours. "
          "Our search applies the rights by itself. A search of your own must filter by the person and their groups: one of them must be "
          "in _cdc_readers and one in _cdc_limited_to. The store does not do that, and with only the first filter people see too much. "
          "Documents whose rights are not known are visible to nobody. ")


def _store(connector_type: str, name: str, login: List[Field], needs: str, tail: List[Field],
           change: Optional[List[Field]] = None) -> Connector:
    return Connector(connector_type=connector_type, category="destination", name=name, group="vectors", erases_people=True,
                     fields=[*login, *_CONTENT, *_EMBEDDINGS, *_RIGHTS, *tail, *_CHANGE, *(change or [])], needs=_NEEDS + needs)


_SEARCH_LOGIN = [
    Field(key="url", label="Address", address=True, required=True, help="With the port, such as https://name:9200."),
    Field(key="auth", label="Login", kind="choice", choices=["password", "api_key", "none"], default="password",
          help="How this product signs in to the store. none only fits a store that asks for no login."),
    Field(key="user", label="User", required=True, show_if={"auth": "password"}),
    Field(key="password", label="Password", secret=True, required=True, show_if={"auth": "password"}),
    Field(key="api_key", label="API key", secret=True, required=True, show_if={"auth": "api_key"}, help="It must be allowed to create indexes."),
]


CONNECTORS: List[Connector] = [
    _store("pgvector", "PostgreSQL with pgvector", [
        Field(key="host", label="Host", address=True, required=True),
        Field(key="port", label="Port", kind="number", default=5432, address=True),
        Field(key="database", label="Database", required=True, address=True),
        Field(key="user", label="User", required=True),
        Field(key="password", label="Password", secret=True),
        Field(key="sslmode", label="Encryption", kind="choice", guards=True, choices=["verify-full", "require", "disable"], default="verify-full",
              help="require encrypts but does not check the certificate."),
    ], "Needs pgvector 0.7 or newer, and a user that may create tables. Up to 4000 dimensions get an index; with more, every search "
       "reads the whole table. Erased people are removed from the tables at once and from the files by a vacuum, unless a long "
       "transaction still runs; the write-ahead log, replicas that lag and backups keep them for as long as you keep those.",
           [_FILTER, _CA, _PLAIN]),
    _store("qdrant", "Qdrant", [
        Field(key="url", label="Address", address=True, required=True, help="With the port, such as https://name:6333."),
        Field(key="api_key", label="API key", secret=True, help="It must be allowed to create collections."),
    ], "Erased people are no longer found at once. Qdrant takes them out of its files later, when enough of a segment is deleted; it names "
       "no fixed time, and on a quiet collection it can be long. Snapshots keep them until you delete the snapshots.",
           [_FILTER, _VERIFY, _CA, _PLAIN]),
    _store("opensearch", "OpenSearch", _SEARCH_LOGIN, "Needs OpenSearch 2.9 or newer with the k-NN plugin, and a user that may create indexes. Login with AWS IAM is not supported. "
       "Erased people are no longer found at once, and we ask OpenSearch to rewrite its files without them; it can keep them up to "
       "12 hours or longer when a copy of the index is away. Snapshots keep them until you delete the snapshots.",
           [_VERIFY, _CA, _PLAIN]),
    _store("elasticsearch", "Elasticsearch", _SEARCH_LOGIN,
           "Needs Elasticsearch 8.12 or newer, and a user that may create indexes. At most 4096 dimensions. Elasticsearch Serverless is not "
           "supported. The key is the encoded one that Elasticsearch shows when it is made. Erased people are no longer found at once, and we "
           "ask Elasticsearch to rewrite its files without them; it can keep them longer in large files. Snapshots keep them until you "
           "delete the snapshots.",
           [_VERIFY, _CA, _PLAIN]),
    _store("pinecone", "Pinecone", [
        Field(key="api_key", label="API key", secret=True, required=True, help="Of the Pinecone project that the index is in."),
        Field(key="index", label="Index", address=True, required=True, help="Made if it does not exist. Tables become namespaces in it."),
        Field(key="cloud", label="Cloud for a new index", kind="choice", choices=["", "aws", "gcp", "azure"], default="",
              help="Only needed when the index does not exist yet."),
        Field(key="region", label="Region for a new index", help="Such as us-east-1."),
    ], "Only serverless indexes with dense vectors work. Words are searched only when languages of the word forms are chosen and the distance is dot; "
       "Pinecone does not weigh how rare a word is. Text and all columns are stored at Pinecone too, at most 40 KB per piece. "
       "Erased people are no longer found at once; Pinecone says it can retain deleted data for up to 90 days, and backups keep them "
       "until you delete the backups.",
           [_CA, _PLAIN],
           # One index holds vectors of one length and distance, so a new model often needs another one.
           [Field(key="next_index", label="Index for the new model", address=True, managed=True, show_if=_ON)]),
]

# What it takes to only read a store that somebody else filled.
_LOGIN = {"pgvector": ("host", "port", "database", "user", "password", "sslmode", "ca_certificate", "allow_http"),
          "qdrant": ("url", "api_key", "verify_tls", "ca_certificate", "allow_http"),
          "opensearch": ("url", "auth", "user", "password", "api_key", "verify_tls", "ca_certificate", "allow_http"),
          "elasticsearch": ("url", "auth", "user", "password", "api_key", "verify_tls", "ca_certificate", "allow_http"),
          "pinecone": ("api_key", "index", "ca_certificate", "allow_http")}
READ_ONLY: List[Connector] = [
    Connector(connector_type=c.connector_type, category="destination", name=c.name, group="vectors",
              fields=[f.model_copy(update={"help": ""}) if f.key in ("api_key", "index") else f for f in c.fields if f.key in _LOGIN[c.connector_type]],
              needs="A login that may only read is enough, and the safest.")
    for c in CONNECTORS]
TYPES = tuple(_LOGIN)
