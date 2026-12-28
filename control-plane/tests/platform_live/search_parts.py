"""What the search tests need around the control plane: a sign-in service, an embedding server, and a
capture worker that writes into Redis what contract/README.md describes."""
import hashlib
import json
import re
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import httpx
from cryptography.hazmat.primitives.asymmetric import rsa
from cryptography.hazmat.primitives.serialization import Encoding, NoEncryption, PrivateFormat
from jose import jwk, jwt

SCHEMA = "drive"
TABLES = {
    "pages": (["id"], {"id": "string", "title": "string", "body": "string"}),
    "access": (["item_table", "item_id"], {"item_table": "string", "item_id": "string", "readers": "list", "limited_to": "list",
                                           "state": "string", "note": "string"}),
    "principals": (["principal_id"], {"principal_id": "string", "kind": "string", "name": "string", "email": "string", "matches": "list",
                                      "state": "string", "note": "string"}),
}


def vector(text, dims):
    """Texts with the same words are close to each other. One word in singular and plural is the same."""
    out = [0.01] * dims
    for word in re.findall(r"[a-z]+?(?=s?\b)", text.lower()):
        out[int(hashlib.sha256(word.encode()).hexdigest(), 16) % dims] += 1
    return out


def poor(text, dims):
    """A bad model: it takes questions about holidays for ones about the salary."""
    return [1.0 if (i == 0) == bool(re.search("salary|holidays", text.lower())) else 0.01 for i in range(dims)]


class Outside:
    """The sign-in service and the embedding server."""

    def __init__(self):
        key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
        self.pem = key.private_bytes(Encoding.PEM, PrivateFormat.PKCS8, NoEncryption()).decode()
        public = {k: v.decode() if isinstance(v, bytes) else v for k, v in jwk.construct(self.pem, "RS256").public_key().to_dict().items()}
        self.texts, outer = [], self  # (model, text, key) of every embedding that was asked for

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def _say(self, body):
                raw = json.dumps(body).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_GET(self):
                self._say({"keys": [{**public, "kid": "k", "use": "sig"}]} if self.path == "/keys"
                          else {"issuer": outer.url, "jwks_uri": outer.url + "/keys"})

            def do_POST(self):
                asked = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                texts = asked["input"] if isinstance(asked["input"], list) else [asked["input"]]
                outer.texts += [(asked["model"], t, self.headers.get("Authorization")) for t in texts]
                dims, embed = {"first": (32, vector), "second": (48, vector), "poor": (16, poor)}[asked["model"]]
                self._say({"data": [{"index": i, "embedding": embed(t, dims)} for i, t in enumerate(texts)], "model": asked["model"]})

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.server.server_port}"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def token(self, email, **more):
        claims = {"iss": self.url, "aud": "search", "sub": "id-" + email, "email": email, "email_verified": True, "exp": int(time.time()) + 600}
        return jwt.encode({**claims, **more}, self.pem, algorithm="RS256", headers={"kid": "k"})


class Capture:
    """Sends rows like the capture worker does."""

    def __init__(self, base, redis, connection_id):
        self.base, self.redis, self.id, self.pos, self.schemas = base, redis, connection_id, 0, {}
        self.http = httpx.Client(base_url=base + "/api/v1/internal", headers={"X-Worker-Token": "test-secret"}, timeout=30)
        redis.sadd("fusion:connect:active_connections", connection_id)

    def _send(self, kind, table, events=(), **more):
        keys, columns = TABLES[table]
        if table not in self.schemas:
            out = self.http.post("/table-schemas", json={
                "connection_id": self.id, "source_schema": "public", "source_table": table, "primary_keys": keys,
                "columns": [{"name": c, "type": t, "nullable": c not in keys} for c, t in columns.items()]})
            out.raise_for_status()
            self.schemas[table] = out.json()["schema_id"]
        self.pos += 1
        message = {"format": 2, "type": kind, "connection_id": self.id, "source_schema": "public", "source_table": table,
                   "dest_schema": SCHEMA, "dest_table": table, "primary_keys": keys, "schema_id": self.schemas[table], "epoch": 1,
                   "safe_pos": [0, self.pos, 0], "snapshot": False, "transform_steps": [], "ts": int(time.time() * 1000), "events": list(events), **more}
        self.redis.xadd(f"fusion:connect:stream:{self.id}", {"task": json.dumps(message)})

    def _events(self, table, rows, op="INSERT"):
        keys, now = TABLES[table][0], int(time.time() * 1000)
        return [{"op": op, "pk": {k: r[k] for k in keys}, "pos": [0, self.pos + 1, i], "ts": now, "after": None if op == "DELETE" else r}
                for i, r in enumerate(rows)]

    def rows(self, table, *rows, snapshot=False):
        self._send("cdc_transform", table, self._events(table, rows), snapshot=snapshot)

    def load(self, source_id, tag, data, again=False):
        for table, rows in data.items():
            self._send("snapshot_begin", table, snapshot=True, reload=again)
            self.rows(table, *rows, snapshot=True)
            self._send("snapshot_complete", table, snapshot=True, loaded=[{"schema": "public", "table": table}])
        self.http.post(f"/sources/{source_id}/first-load", json={"reload": tag, "tables": [
            {"connection_id": self.id, "schema_name": "public", "table_name": t, "status": "completed", "rows": len(r)} for t, r in data.items()]}).raise_for_status()


def page(id_, title, body):
    return {"id": id_, "title": title, "body": body}


def seen(id_, *readers, state="known"):
    return {"item_table": "pages", "item_id": id_, "readers": list(readers), "limited_to": ["anyone"], "state": state, "note": None}


def person(id_, email, *matches):
    return {"principal_id": id_, "kind": "person", "name": id_, "email": email, "matches": [*matches, "anyone"], "state": "known", "note": None}
