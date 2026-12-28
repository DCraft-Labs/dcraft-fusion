"""An organisation in Okta, as far as a complete reading and the System Log need it."""
import time


class Okta:
    def __init__(self, vendor):
        self.url, self.log = vendor.url, []
        self.people = {p: "ACTIVE" for p in ("ann", "bob")}
        self.groups = {"g0": ("BUILT_IN", "Everyone", set()), "g1": ("OKTA_GROUP", "Finance", {"ann", "bob"}), "g2": ("OKTA_GROUP", "Sales", {"bob"})}
        vendor.routes.update({"/api/v1/users": self._users, "/api/v1/groups": self._groups, "/api/v1/logs": self._logs})

    def say(self, kind, **targets):
        self.log.append({"eventType": kind, "target": [{"type": k, "id": v} for k, v in targets.items()]})

    def leave(self, person, group):
        self.groups[group][2].discard(person)
        self.say("group.user_membership.remove", User=person, UserGroup=group)

    def deactivate(self, person):
        self.people[person] = "DEPROVISIONED"
        self.say("user.lifecycle.deactivate", User=person)

    def _user(self, p):
        return {"id": p, "status": self.people[p], "profile": {"firstName": p, "lastName": "X", "email": f"{p}@x.com", "login": f"{p}@x.com"}}

    def _group(self, g):
        kind, name, _ = self.groups[g]
        return {"id": g, "type": kind, "lastMembershipUpdated": "2026-01-01T00:00:00.000Z", "profile": {"name": name, "description": ""}}

    def _allowed(self, r):
        return r.headers.get("Authorization") == "SSWS made-up"

    def _users(self, r):
        if not self._allowed(r):
            return 401, {"errorCode": "E0000011"}, {}
        parts = r.path.split("/")[4:]
        if not parts:
            return [] if "filter" in r.query else [self._user(p) for p, s in self.people.items() if s != "DEPROVISIONED"]
        if parts[1:]:
            return [self._group(g) for g, (kind, _, members) in self.groups.items() if parts[0] in members or kind == "BUILT_IN"]
        return self._user(parts[0])

    def _groups(self, r):
        parts = r.path.split("/")[4:]
        if parts[1:]:
            return [self._user(p) for p in self.groups[parts[0]][2]]
        if parts:
            return self._group(parts[0])
        if "lastMembershipUpdated" in r.query.get("filter", ""):
            return []
        return [self._group(g) for g, (kind, _, _) in self.groups.items() if "BUILT_IN" not in r.query.get("filter", "") or kind == "BUILT_IN"]

    def _logs(self, r):
        start = int(r.query.get("after", 0))
        return 200, self.log[start:], {"Link": f'<{self.url}/api/v1/logs?after={len(self.log)}&filter=x>; rel="next"', "Date": time.strftime("%a, %d %b %Y %H:%M:%S GMT", time.gmtime())}
