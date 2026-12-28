"""Confluence, ServiceNow, Box and Dropbox: documents with the people who may read them."""
from typing import List

from app.connectors.app_fields import every as _every
from app.connectors.file_services import FILE_SERVICES
from app.connectors.spec import Connector, Field

BOX = Connector(
    connector_type="box", category="source", name="Box", group="apps", live_changes=True,
    needs="A platform app in Box with server authentication (client credentials) and App + Enterprise Access, that may make calls with "
          "the as-user header and has the scopes: read and write all files and folders, manage users, manage groups, manage enterprise "
          "properties. An administrator of Box has to authorize it. The source only reads, but Box lets no app download files with less.",
    fields=[
        Field(key="client_id", label="Client ID", required=True, help="Of the app that was made in the Box developer console."),
        Field(key="client_secret", label="Client secret", secret=True, required=True,
              help="On the page of the same app in the Box developer console."),
        Field(key="enterprise_id", label="Enterprise ID", address=True, required=True, help="A number. The admin console of Box shows it."),
        Field(key="users", label="Only the files of these people",
              help="Mail addresses of the owners, separated by commas. Empty means everybody in the enterprise."),
        Field(key="folder_ids", label="Only what is in these folders",
              help="IDs, separated by commas. Also name the people who own the folders."),
        Field(key="previewers", label="People who may only preview can read", kind="switch", default=False,
              help="Box shows them the content but does not let them download it."),
        _every("max_file_mb", "Largest file to read (MB)", 25, "At most 100. Larger files are listed without their text."),
        _every("max_text_kb", "Longest text per file (KB)", 1000, "At most 3000. The rest is cut off and marked."),
        _every("poll_seconds", "Look for changes every (seconds)", 60,
               "Also for changed rights. Every look is a call, and Box plans have a number of calls per month: 60 seconds take about 43,000."),
        _every("compare_hours", "Compare everything every (hours)", 168, "Finds what the events did not tell. Takes a call for each folder."),
        _every("people_seconds", "Read people and groups every (seconds)", 60,
               "From 10 to 3600. Who left a group sees its files no longer than about this time."),
        *FILE_SERVICES,
    ],
)

CONFLUENCE = Connector(
    connector_type="confluence", category="source", name="Confluence Cloud", group="apps", live_changes=True,
    needs="An account of its own that may use Confluence and see every space to be copied. It also has to be named in the view "
          "restrictions of restricted pages: what the account cannot open is not copied. If it is a Confluence administrator, "
          "changed restrictions are also taken from the audit log, which is faster on large sites. OAuth and tokens with scopes "
          "need the scopes read:space, read:space.permission, read:configuration, read:page, read:attachment, read:comment, "
          "read:folder, read:whiteboard, read:database, read:embed, read:content-details, read:user and read:group, each with "
          ":confluence at the end, and read:audit-log:confluence for the audit log.",
    fields=[
        Field(key="url", label="Site address", address=True, required=True, help="Such as https://example.atlassian.net"),
        Field(key="auth", label="Sign in with", kind="choice", default="api token", choices=["api token", "oauth"],
              help="OAuth is for a service account. Atlassian limits OAuth by the hour, so on large sites changes of rights arrive "
                   "much later than with an API token."),
        Field(key="email", label="Mail address of the account", required=True, show_if={"auth": "api token"},
              help="The API token belongs to this account."),
        Field(key="api_token", label="API token", secret=True, required=True, show_if={"auth": "api token"},
              help="Made under id.atlassian.com, Security, API tokens. It has the rights of the account."),
        Field(key="client_id", label="Client ID", required=True, show_if={"auth": "oauth"},
              help="Of the OAuth client that was made for this product."),
        Field(key="client_secret", label="Client secret", secret=True, required=True, show_if={"auth": "oauth"},
              help="Shown when the OAuth client is made. Reading stops when it expires."),
        Field(key="cloud_id", label="Cloud ID", address=True, help="Needed for OAuth and for tokens with scopes."),
        Field(key="spaces", label="Only these spaces", help="Keys, separated by commas. Empty means all except personal spaces."),
        Field(key="include_personal", label="Also read personal spaces", kind="switch", default=False,
              help="Only matters when no spaces are named above."),
        Field(key="include_comments", label="Add comments to the text of a page", kind="switch", default=True,
              help="Then a search also finds what was written in the comments."),
        _every("requests_per_second", "Requests per second, at most", 6,
               "At most 30. Confluence announces no changed restrictions, so all pages are compared all the time: "
               "a large site is compared faster with more. Leave it at 6 for OAuth."),
        _every("max_file_mb", "Largest attachment to read (MB)", 25, "At most 100. Larger ones are listed without their text."),
        _every("max_text_kb", "Longest text per page or file (KB)", 1000, "At most 3000. The rest is cut off and marked."),
        _every("poll_seconds", "Look for changes every (seconds)", 30, "Large sites take longer for one comparison."),
        _every("compare_hours", "Send all rights again every (hours)", 24, "A safety net. Deletes are found much sooner."),
        _every("people_seconds", "Read people, groups and rights of spaces every (seconds)", 60,
               "From 10 to 3600. Who left a group sees its pages no longer than about this time."),
        *FILE_SERVICES,
    ],
)

DROPBOX = Connector(
    connector_type="dropbox", category="source", name="Dropbox (teams)", group="apps", live_changes=True,
    needs="A Dropbox app with full access and the permissions team_info.read, members.read, groups.read, events.read, team_data.member, "
          "team_data.content.read, files.metadata.read, files.content.read and sharing.read. An administrator of the team has to allow it "
          "once with offline access, which gives the refresh token. Personal accounts and teams without an activity log cannot be read.",
    fields=[
        Field(key="app_key", label="App key", required=True, help="On the page of the app in the Dropbox App Console."),
        Field(key="app_secret", label="App secret", secret=True, required=True, help="On the page of the app in the Dropbox App Console."),
        Field(key="refresh_token", label="Refresh token", secret=True, required=True, help="From an administrator who stays in the team."),
        Field(key="look_in", label="Where to look", kind="choice", default="shared folders",
              choices=["shared folders", "private folders", "both"], help="Shared folders include the team folders."),
        Field(key="folders", label="Only these shared folders", kind="long_text",
              help="Names or IDs, one per line, with the shared folders in them. Empty means all."),
        Field(key="users", label="Only the private folders of these people", help="Mail addresses, separated by commas. Empty means all."),
        _every("max_file_mb", "Largest file to read (MB)", 25, "At most 100. Larger files are listed without their text."),
        _every("max_text_kb", "Longest text per file (KB)", 1000, "At most 3000. The rest is cut off and marked."),
        _every("poll_seconds", "Look for changes every (seconds)", 30, "Also for changed rights that the activity log tells."),
        _every("rights_minutes", "Read the members of all folders every (minutes)", 5, "Finds changed rights that the activity log did not tell."),
        _every("compare_hours", "Compare everything every (hours)", 24, "Finds what the change feed did not tell."),
        _every("people_seconds", "Read people and groups every (seconds)", 60,
               "From 10 to 3600. Who left a group sees its files no longer than about this time."),
        *FILE_SERVICES,
    ],
)

_RULES_HELP = (
    "ServiceNow decides row by row who may read a table, with rules and scripts that cannot be copied. Without a rule from you, an AI search "
    "shows the rows of a table to nobody. With one, YOUR rule decides, and the access rules of ServiceNow are not checked: everybody it names "
    "sees all columns it names. A JSON list, such as "
    '[{"table": "incident", "columns": ["number", "short_description"], "people": ["caller_id", "assigned_to"], '
    '"groups": ["assignment_group"], "roles": ["itil"]}]. '
    '"columns" is what is copied, so leave out internal notes. "people" and "groups" are columns that lead to them.'
)

SERVICENOW = Connector(
    connector_type="servicenow", category="source", name="ServiceNow", group="apps", live_changes=True,
    needs="An account only for this, that may read every row and column of the chosen tables, kb_knowledge, sys_attachment, kb_knowledge_base, "
          "user_criteria, the four tables kb_uc_..._mtom, sys_user, sys_user_group, sys_user_grmember, sys_user_role, sys_user_has_role, "
          "sys_db_object, sys_dictionary and sys_properties. For OAuth, an administrator allows the client credentials grant and names this "
          "account as the user of the application. HR knowledge also needs the role sn_hr_core.content_reader.",
    fields=[
        Field(key="url", label="Address of ServiceNow", address=True, required=True, help="Such as https://example.service-now.com"),
        Field(key="auth", label="Sign in with", kind="choice", default="basic", choices=["basic", "oauth"],
              help="Basic is a user name and a password. OAuth needs the release Washington DC or newer."),
        Field(key="username", label="User name", required=True, show_if={"auth": "basic"}),
        Field(key="password", label="Password", secret=True, required=True, show_if={"auth": "basic"}),
        Field(key="client_id", label="Client ID", required=True, show_if={"auth": "oauth"},
              help="Of the OAuth client that was made for this product."),
        Field(key="client_secret", label="Client secret", secret=True, required=True, show_if={"auth": "oauth"},
              help="Shown when the OAuth client is made. Reading stops when it expires."),
        Field(key="knowledge", label="Copy knowledge articles and their attachments", kind="switch", default=True,
              help="Off: only the other tables are copied."),
        Field(key="tables", label="Also copy these tables", help="Names, separated by commas, such as incident, change_request, problem."),
        Field(key="rules", label="Your own rules for who may read these tables", kind="long_text", help=_RULES_HELP),
        _every("max_file_mb", "Largest attachment to read (MB)", 25, "At most 100. Larger ones are listed without their text."),
        _every("max_text_kb", "Longest text per article or attachment (KB)", 1000, "At most 3000. The rest is cut off and marked."),
        _every("poll_seconds", "Look for changes every (seconds)", 30, "Also for changed rights and deletes. At least 10."),
        _every("people_seconds", "Read people, groups and knowledge bases every (seconds)", 60,
               "At least 30. Who left a group sees its articles no longer than about this time."),
        _every("compare_minutes", "Compare everything every (minutes)", 30,
               "At least 10. Finds articles that became invalid, and changes that ServiceNow did not date."),
        *FILE_SERVICES,
    ],
)

CONNECTORS: List[Connector] = [BOX, CONFLUENCE, DROPBOX, SERVICENOW]
