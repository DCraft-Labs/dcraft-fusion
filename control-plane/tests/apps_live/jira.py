"""A Jira Cloud site with one project. The answers are the same as in platform-go/internal/connect/jira/jira_test.go."""
import re


class Site:
    def __init__(self, vendor):
        self.group, self.gone, self.secret = ["ann", "bob"], set(), set()
        self.fresh: set[str] = set()
        vendor.routes["/rest/api/3/"] = self.answer

    def issue(self, number):
        level = {"security": {"id": "70", "name": "Secret"}} if number in self.secret else {}
        return {"id": number, "key": f"P-{number}", "fields": {
            "project": {"id": "1", "key": "P"}, "summary": f"issue {number}", "updated": "2026-01-01T10:00:00.000+0100",
            "comment": {"comments": [], "total": 0}, "reporter": {"accountId": "ann"}, **level}}

    def answer(self, request):
        path = request.path.removeprefix("/rest/api/3/")
        there = [n for n in ("100", "101") if n not in self.gone]

        def values(*items):
            return {"values": list(items), "isLast": True, "total": len(items)}

        fixed = {
            "myself": {"accountId": "me"},
            "mypermissions": {"permissions": {"ADMINISTER": {"havePermission": True}}},
            "project/search": values({"id": "1", "key": "P", "style": "classic", "lead": {"accountId": "ann"}}),
            "project/1/permissionscheme": {"id": 500},
            "permissionscheme/500": {"id": 500, "permissions": [{"permission": "BROWSE_PROJECTS", "holder": {"type": "applicationRole"}}]},
            "project/1/role": {},
            "project/1/issuesecuritylevelscheme": {"id": 7},
            "issuesecurityschemes/7/members": values({"issueSecurityLevelId": "70", "holder": {"type": "reporter"}}),
            "group/bulk": values({"groupId": "g", "name": "users"}),
            "group/member": values(*({"accountId": who} for who in self.group)),
            "applicationrole": [{"key": "jira-software", "groupDetails": [{"groupId": "g"}]}],
        }
        if path in fixed:
            return fixed[path]
        if path == "users/search":
            return [{"accountId": who, "accountType": "atlassian", "active": True, "emailAddress": f"{who}@x.com"}
                    for who in ("ann", "bob")] if request.query.get("startAt", "0") == "0" else []
        if path == "search/jql":
            only = self.fresh if "updated >=" in request.json.get("jql", "") else set(there)
            return {"issues": [self.issue(n) for n in there if n in only], "isLast": True}
        if path == "issue/bulkfetch":
            return {"issues": [self.issue(n) for n in request.json["issueIdsOrKeys"] if n in there], "issueErrors": []}
        found = re.fullmatch(r"issue/(\d+)", path)
        if found and found[1] in there:
            return self.issue(found[1])
        return None
