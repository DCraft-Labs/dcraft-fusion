"""Google Drive, SharePoint, Microsoft Entra, Okta, Salesforce, Jira, REST and webhooks."""
from typing import List

from app.connectors import documents, saas
from app.connectors.app_fields import every as _every
from app.connectors.file_services import FILE_SERVICES
from app.connectors.spec import Connector, Field

_FILES = [
    _every("max_file_mb", "Largest file to read (MB)", 25, "At most 100. Larger files are listed without their text."),
    _every("max_text_kb", "Longest text per file (KB)", 1000, "At most 3000. The rest is cut off and marked."),
    _every("poll_seconds", "Look for changes every (seconds)", 30, "Also for changed rights of files."),
    _every("compare_hours", "Compare everything every (hours)", 24, "Finds what the change feed did not tell."),
    _every("people_seconds", "Read people and groups every (seconds)", 60, "From 10 to 3600. Who left a group sees its files no longer than about this time."),
]

_ENTRA_LOGIN = [
    Field(key="tenant_id", label="Directory (tenant) ID", address=True, required=True,
          help="On the overview page of the app registration, as Directory (tenant) ID."),
    Field(key="client_id", label="Application (client) ID", required=True,
          help="On the overview page of the app registration, as Application (client) ID."),
    Field(key="auth", label="Sign in with", kind="choice", default="certificate", choices=["certificate", "client secret"],
          help="A certificate is safer: its private key is never sent."),
    Field(key="certificate", label="Certificate (PEM)", kind="long_text", required=True, show_if={"auth": "certificate"},
          help="The certificate itself, from BEGIN CERTIFICATE to END CERTIFICATE. Its public half is stored in the app registration."),
    Field(key="private_key", label="Private key (PEM)", kind="long_text", secret=True, required=True, show_if={"auth": "certificate"},
          help="It belongs to the certificate above."),
    Field(key="client_secret", label="Client secret", secret=True, required=True, show_if={"auth": "client secret"},
          help="Its value, not its ID. Microsoft shows it only once, when it is made."),
]

# Checked by app/services/platform/rights_gate.py; the connector itself does not need it.
_EVERYONE = Field(
    key="everyone_may_read", label="Everybody may read these rows", kind="switch", default=False,
    help="These rows do not say who may read them. While this is off, an AI search shows them to nobody.")

_TABLES_HELP = (
    'A JSON list, one entry per table, such as [{"name": "orders", "path": "/v1/orders", "items": "data", "key": "id", '
    '"paging": {"type": "page", "param": "page"}, "cursor": {"field": "updated_at", "param": "updated_since"}}]. '
    'Add "complete": true when the list without a cursor holds everything, so that deletes are noticed.'
)

CONNECTORS: List[Connector] = [
    Connector(
        connector_type="google_drive", category="source", name="Google Drive", group="apps", live_changes=True,
        needs="A service account with domain-wide delegation for the scopes drive.readonly, admin.directory.user.readonly and "
              "admin.directory.group.readonly, and an administrator it may act as.",
        fields=[
            Field(key="service_account", label="Key of the service account (JSON)", kind="long_text", secret=True, required=True,
                  help="The whole JSON file that Google made for the key."),
            Field(key="act_as", label="Read files as", help="The mail address of a person who may open the files."),
            Field(key="directory_admin", label="Read people and groups as",
                  help="The mail address of an administrator. Needed to know who is in a group."),
            Field(key="look_in", label="Where to look", kind="choice", default="shared drives",
                  choices=["shared drives", "files of the account", "both"],
                  help="files of the account: those of the person named under Read files as."),
            Field(key="drive_ids", label="Only these shared drives", help="IDs, separated by commas. Empty means all."),
            Field(key="users", label="Also read the files of these people", help="Mail addresses, separated by commas."),
            *_FILES,
            *FILE_SERVICES,
        ],
    ),
    Connector(
        connector_type="sharepoint", category="source", name="SharePoint and OneDrive", group="apps", live_changes=True,
        needs="An app in Microsoft Entra with the application permissions Sites.FullControl.All, User.Read.All and "
              "GroupMember.Read.All. Members of SharePoint groups can only be read with a certificate and the SharePoint "
              "permission Sites.FullControl.All.",
        fields=[
            *[f if f.key != "auth" else f.model_copy(update={"help": "With a client secret, nobody sees files through SharePoint groups."})
              for f in _ENTRA_LOGIN],
            Field(key="sites", label="Only these sites", kind="long_text", help="Web addresses, one per line. Empty means all sites."),
            Field(key="include_onedrive", label="Also read personal OneDrives", kind="switch", default=False,
                  help="The files that each person keeps for themselves."),
            *_FILES,
            *FILE_SERVICES,
        ],
    ),
    Connector(
        connector_type="entra", category="source", name="Microsoft Entra ID (people and groups)", group="apps", live_changes=True,
        needs="An app in Microsoft Entra with the application permissions User.Read.All and GroupMember.Read.All. "
              "Its groups can also decide what people find in AI search: switch that on after saving.",
        fields=[*_ENTRA_LOGIN, _every("poll_seconds", "Look for changes every (seconds)", 30)],
    ),
    Connector(
        connector_type="okta", category="source", name="Okta", group="apps", live_changes=True,
        needs="An API services app in Okta that signs in with a public key, with the scopes okta.users.read, okta.groups.read and "
              "okta.logs.read granted by a super administrator, and with the administrator role Read-only Administrator. "
              "Its groups can also decide what people find in AI search: switch that on after saving.",
        fields=[
            Field(key="url", label="Address of Okta", address=True, required=True,
                  help="Such as https://example.okta.com, without -admin. Your own domain works too."),
            Field(key="auth", label="Sign in with", kind="choice", default="private key", choices=["private key", "api token"],
                  help="Okta recommends the private key. An API token has all rights of the person who made it."),
            Field(key="client_id", label="Client ID", required=True, show_if={"auth": "private key"},
                  help="Of the OAuth client that was made for this product."),
            Field(key="private_key", label="Private key (PEM)", kind="long_text", secret=True, required=True,
                  show_if={"auth": "private key"}, help="An RSA key. Its public half is stored in the app."),
            Field(key="key_id", label="Key ID", show_if={"auth": "private key"}, help="Needed when the app has more than one key."),
            Field(key="api_token", label="API token", secret=True, required=True, show_if={"auth": "api token"},
                  help="Made in the administration of Okta under Security, API."),
            _every("poll_seconds", "Look for changes every (seconds)", 30, "From 10 to 3600."),
            _every("compare_hours", "Compare everything every (hours)", 1, "Finds what Okta did not announce."),
        ],
    ),
    Connector(
        connector_type="salesforce", category="source", name="Salesforce", group="apps", live_changes=True,
        needs="A connected app with the client credentials flow. Its user needs the permissions API Enabled, View All Data, "
              "View Setup and Configuration, and Manage Sharing.",
        fields=[
            Field(key="url", label="My Domain address", address=True, required=True, help="Such as https://example.my.salesforce.com"),
            Field(key="client_id", label="Consumer key", required=True, help="Shown on the page of the connected app in Salesforce."),
            Field(key="client_secret", label="Consumer secret", secret=True, required=True,
                  help="Shown on the page of the connected app in Salesforce."),
            Field(key="objects", label="Objects", kind="long_text",
                  help="API names, separated by commas. Empty means the usual ones and all custom objects."),
            _every("poll_seconds", "Look for changes every (seconds)", 30, "Also for new and removed shares."),
            _every("people_seconds", "Read people and permissions every (seconds)", 60,
                   "From 30 to 3600. Who left a group or lost a permission sees its records no longer than about this time."),
            _every("rights_hours", "Read all sharing again every (hours)", 6,
                   "A safety net. Removed shares are normally found within a minute by counting."),
            _every("api_percent", "Share of the daily API requests to use (percent)", 40,
                   "From 1 to 100. When it is used up, Salesforce is read less often, and changes of rights arrive later."),
        ],
    ),
    Connector(
        connector_type="jira", category="source", name="Jira Cloud", group="apps", live_changes=True,
        needs="An account with the global permissions Administer Jira and Browse users and groups, that may browse the projects.",
        fields=[
            Field(key="url", label="Site address", address=True, required=True, help="Such as https://example.atlassian.net"),
            Field(key="auth", label="Sign in with", kind="choice", default="api token", choices=["api token", "oauth"],
                  help="api token: an account with its token. oauth: a client with its secret."),
            Field(key="email", label="Mail address of the account", required=True, show_if={"auth": "api token"},
                  help="The API token belongs to this account."),
            Field(key="api_token", label="API token", secret=True, required=True, show_if={"auth": "api token"},
                  help="Made under id.atlassian.com, Security, API tokens. It has the rights of the account."),
            Field(key="client_id", label="Client ID", required=True, show_if={"auth": "oauth"},
                  help="Of the OAuth client that was made for this product."),
            Field(key="client_secret", label="Client secret", secret=True, required=True, show_if={"auth": "oauth"},
                  help="Shown when the OAuth client is made. Reading stops when it expires."),
            Field(key="cloud_id", label="Cloud ID", address=True, help="Needed for OAuth and for tokens with scopes."),
            Field(key="projects", label="Only these projects", help="Keys, separated by commas. Empty means all."),
            _every("poll_seconds", "Look for changes every (seconds)", 30, "Also for changed rights of issues."),
            _every("compare_hours", "Compare everything at least every (hours)", 6,
                   "Finds deletes, which Jira does not announce. Small sites are compared every minute, large ones less often."),
            _every("people_seconds", "Read people and rules every (seconds)", 60,
                   "From 30 to 3600. Who left a group or role sees its issues no longer than about this time. "
                   "With OAuth, large sites are read less often, because Jira limits it by the hour."),
        ],
    ),
    Connector(
        connector_type="rest", category="source", name="REST API", group="apps",
        needs="The address must be reachable from the internet: internal addresses are refused.",
        fields=[
            Field(key="url", label="Base address", address=True, required=True,
                  help="The part that all tables share, such as https://api.example.com."),
            Field(key="auth", label="Sign in with", kind="choice", default="none", choices=["none", "header", "query", "basic", "oauth"],
                  help="header and query send a key. basic sends a user name and password. oauth fetches a token first."),
            Field(key="key", label="Key for a header or the query", secret=True, help="Needed for header and query."),
            Field(key="key_name", label="Name of the header or parameter", help="Empty means the header Authorization."),
            Field(key="key_prefix", label="Word before the key", show_if={"auth": "header"}, help="Such as Bearer."),
            Field(key="username", label="User name", required=True, show_if={"auth": "basic"}),
            Field(key="password", label="Password", secret=True, show_if={"auth": "basic"}),
            Field(key="token_url", label="Address for tokens", address=True, required=True, show_if={"auth": "oauth"},
                  help="Where the API hands out tokens, such as https://example.com/oauth/token."),
            Field(key="client_id", label="Client ID", required=True, show_if={"auth": "oauth"},
                  help="Of the OAuth client that was made for this product."),
            Field(key="client_secret", label="Client secret", secret=True, required=True, show_if={"auth": "oauth"},
                  help="Shown when the OAuth client is made. Reading stops when it expires."),
            Field(key="scope", label="Scope", show_if={"auth": "oauth"},
                  help="The rights to ask for, separated by spaces. Empty when the server asks for none."),
            Field(key="secret_in_form", label="Send the secret in the form instead of a header", kind="switch", default=False,
                  show_if={"auth": "oauth"}, help="Only when the API refuses the usual way."),
            Field(key="tables", label="Tables", kind="long_text", required=True, help=_TABLES_HELP),
            _EVERYONE,
            _every("requests_per_second", "Requests per second, at most", 5, "Up to 1000. Ask the owner of the API what it allows."),
            _every("requests_at_once", "Requests at the same time, at most", 1,
                   "Up to 16. Only for paging by page or offset, and only when the API allows it."),
            _every("poll_seconds", "Look for changes every (seconds)", 300),
            _every("compare_hours", "Compare complete lists every (hours)", 24, "Only for tables with a cursor and \"complete\"."),
        ],
    ),
    Connector(
        connector_type="webhook", category="source", name="Webhook", group="apps",
        needs="The sender must reach the webhook port of the connect service (8184) through HTTPS, and sign its events. The page of the source shows the address once it is saved.",
        fields=[
            Field(key="endpoint", label="Name of the endpoint", required=True, help="3 to 64 small letters, digits or -. The last part of the address."),
            Field(key="own_address", label="Only its own address", kind="switch", default=False, managed=True),  # see webhook_addresses.py
            Field(key="scheme", label="How events are signed", kind="choice", required=True, default="standard",
                  choices=["standard", "github", "stripe", "slack", "shopify", "generic"],
                  help="Generic means HMAC-SHA256 of the body as hex in a header."),
            Field(key="signature_header", label="Header with the signature", required=True, show_if={"scheme": "generic"},
                  help="The sender's documentation names it, such as X-Signature."),
            Field(key="secret", label="Signing secret", secret=True, required=True, help="At least 16 characters."),
            Field(key="previous_secret", label="Previous signing secret", secret=True, help="Still accepted while the sender changes over."),
            _EVERYONE,
            Field(key="split_lists", label="One row for each entry of a list", kind="switch", default=False,
                  help="For senders that put many events into one request, as a JSON list of up to 10,000 entries."),
            _every("max_kb", "Largest event (KB)", 1024, "At most 3072. For a list: the whole request."),
        ],
    ),
] + documents.CONNECTORS + saas.CONNECTORS
