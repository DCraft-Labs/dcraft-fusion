"""HubSpot, Stripe, Notion, NetSuite, SAP and tools of MCP servers.

None of them says through the interface that is used who may read a row, so each source asks its
owner: see app/services/platform/rights_gate.py.
"""
from typing import List

from app.connectors.app_fields import every as _every
from app.connectors.spec import Connector, Field

_EVERYONE = Field(
    key="everyone_may_read", label="Everybody may read these rows", kind="switch", default=False,
    help="These rows do not say who may read them. While this is off, an AI search shows them to nobody.")

_POLL = "Look for changes every (seconds)"
_COMPARE = _every("compare_hours", "Compare everything every (hours)", 24, "Finds deleted records. From 1 to 168.")


def _oauth(when: str) -> List[Field]:
    show = {"auth": when}
    return [
        Field(key="token_url", label="Token address", address=True, required=True, show_if=show,
              help="Where the server hands out tokens, such as https://example.com/oauth/token."),
        Field(key="client_id", label="Client ID", required=True, show_if=show, help="Of the OAuth client that was made for this product."),
        Field(key="client_secret", label="Client secret", secret=True, required=True, show_if=show,
              help="Shown when the OAuth client is made. Reading stops when it expires."),
        Field(key="scope", label="Scope", show_if=show, help="The rights to ask for, separated by spaces. Empty when the server asks for none."),
    ]


def _source(kind: str, name: str, needs: str, fields: List[Field], live: bool = True) -> Connector:
    return Connector(connector_type=kind, category="source", name=name, group="apps", live_changes=live,
                     needs=needs, fields=[*fields, _EVERYONE])


CONNECTORS: List[Connector] = [
    _source(
        "hubspot", "HubSpot",
        "A service key (or an existing private app) with the read scopes of the records and of their properties, such as "
        "crm.objects.contacts.read and crm.schemas.contacts.read.",
        [
            Field(key="access_token", label="Access token", secret=True, required=True, help="Of the service key or the private app in HubSpot."),
            Field(key="objects", label="Kinds of records", default="contacts, companies, deals, tickets",
                  help="Separated by commas. Custom objects by their ID, such as 2-123."),
            _every("poll_seconds", _POLL, 60, "At least 30."),
            _COMPARE,
        ]),
    _source(
        "stripe", "Stripe",
        "A restricted key with read rights for the chosen tables and for events. Secret keys are refused. After a pause of "
        "more than 29 days a table is emptied and read again, because Stripe keeps its events for 30 days.",
        [
            Field(key="api_key", label="Restricted key (rk_…)", secret=True, required=True, help="Made in Stripe under Developers, API keys."),
            Field(key="objects", label="Tables", default="customers, products, prices, subscriptions, invoices, charges, refunds",
                  help="Also: payment_intents, disputes, coupons."),
            _every("poll_seconds", _POLL, 60, "At least 10."),
        ]),
    _source(
        "notion", "Notion",
        "An internal integration with the capability to read content, and the pages shared with it. Notion does not say "
        "through its API who may see a page.",
        [
            Field(key="token", label="Secret of the integration", secret=True, required=True, help="On the page of the integration in Notion."),
            Field(key="read_content", label="Copy the text of the pages", kind="switch", default=True,
                  help="Off: only the titles and properties are copied."),
            _every("max_text_kb", "Longest text per page (KB)", 500, "At most 3000. The rest is cut off and marked."),
            Field(key="users", label="Also copy the members", kind="switch", default=False,
                  help="Needs the capability to read user information."),
            _every("poll_seconds", _POLL, 60, "At least 30. Notion allows about 3 requests a second."),
            _every("compare_hours", "Compare everything every (hours)", 24, "Finds pages that are no longer shared."),
        ]),
    _source(
        "netsuite", "NetSuite",
        "An integration with OAuth 2.0 client credentials, a certificate mapped to a role, and for that role the permissions "
        "REST Web Services, Log in using OAuth 2.0 Access Tokens, SuiteAnalytics Workbook and view on each record type.",
        [
            Field(key="account", label="Account ID", address=True, required=True, help="Such as 1234567 or 1234567_SB1."),
            Field(key="client_id", label="Client ID of the integration", required=True,
                  help="NetSuite shows it only once, when the integration is made."),
            Field(key="certificate_id", label="Certificate ID", required=True,
                  help="NetSuite shows it in the list of the client credentials, beside the certificate."),
            Field(key="private_key", label="Private key (PEM)", kind="long_text", secret=True, required=True,
                  help="RSA of 3072 or 4096 bits."),
            Field(key="records", label="Record types", default="customer, vendor, item, transaction, employee",
                  help="Table names of SuiteQL, separated by commas. Each needs a numeric id."),
            Field(key="changed_column", label="Column with the date of the last change", default="lastmodifieddate",
                  help="\"none\" reads everything again each time, for at most 300,000 rows."),
            _every("poll_seconds", _POLL, 60, "At least 30."),
            _COMPARE,
        ]),
    _source(
        "sap", "SAP (OData)",
        "An OData service of S/4HANA or SAP Gateway and a technical (communication) user or OAuth client that may read it. "
        "Older SAP systems need SAP Gateway with OData services switched on.",
        [
            Field(key="url", label="Address of the OData service", address=True, required=True,
                  help="The service root, such as https://example.com/sap/opu/odata/sap/API_BUSINESS_PARTNER"),
            Field(key="entity_sets", label="Entity sets", required=True, help="Separated by commas, such as A_BusinessPartner."),
            Field(key="sap_client", label="SAP client", help="Three digits, only where the system has several."),
            Field(key="auth", label="Sign in with", kind="choice", default="communication user",
                  choices=["communication user", "oauth client credentials"],
                  help="A user made for this system, never the user of a person."),
            Field(key="username", label="User name", required=True, show_if={"auth": "communication user"}),
            Field(key="password", label="Password", secret=True, required=True, show_if={"auth": "communication user"}),
            *_oauth("oauth client credentials"),
            Field(key="deltas", label="Use delta links", kind="switch", default=True,
                  help="Off: everything is read and compared each time, for at most 300,000 rows per set."),
            _every("poll_seconds", _POLL, 300, "At least 30."),
            _COMPARE,
        ]),
    _source(
        "mcp_tool", "MCP tool",
        "An MCP server over HTTPS with a tool that only reads and answers with JSON. The tool is called again every time.",
        [
            Field(key="url", label="Address of the MCP server", address=True, required=True, help="Must begin with https://."),
            Field(key="auth", label="Sign in with", kind="choice", default="bearer token",
                  choices=["bearer token", "oauth client credentials", "none"], help="What the MCP server asks for."),
            Field(key="token", label="Token", secret=True, show_if={"auth": "bearer token"},
                  help="Sent with every call. Reading stops when it expires."),
            *_oauth("oauth client credentials"),
            Field(key="tables", label="Tables", kind="long_text", required=True, help=(
                'A JSON list, such as [{"name": "orders", "tool": "list_orders", "arguments": {}, "items": "results", '
                '"key": "id", "page": {"argument": "cursor", "next": "next_cursor"}, "complete": true}]. "complete" means '
                "that the tool lists everything, so that missing items are deleted.")),
            Field(key="tool_only_reads", label="These tools only read", kind="switch", default=False,
                  help="Needed for a tool that does not say so itself. A tool that says it destroys is never called."),
            _every("requests_per_second", "Calls per second, at most", 5, "Up to 1000. Ask the owner of the server what it allows."),
            _every("poll_seconds", _POLL, 300, "At least 30."),
        ], live=False),
]
