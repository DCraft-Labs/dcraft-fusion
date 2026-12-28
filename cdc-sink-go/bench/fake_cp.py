"""Minimal fake control plane for cdc-worker-rust end-to-end tests.

Serves exactly the 5 endpoints the worker calls. One Mongo source (db e2e,
collection orders) routed ONLY through the transform bridge (Iceberg-style
destination), i.e. no legacy cdc:* stream route, matching the UAT setup.
"""
import json
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

MONGO_PORT = int(sys.argv[2]) if len(sys.argv) > 2 else 27020
MONGO_HOST = sys.argv[3] if len(sys.argv) > 3 else "localhost"
SOURCE_ID = "11111111-2222-3333-4444-555555555555"
SOURCE = {
    "source_id": SOURCE_ID,
    "connector_type": "mongodb",
    "host": MONGO_HOST,
    "port": MONGO_PORT,
    "database_name": "e2e",
    "username": "",
    "password": "",
    "bank_id": "bank1",
    "tenant_id": "tenant1",
    "assigned_tables": [{"schema_name": "e2e", "table_name": "orders"}],
    "auth_source": None,
}
ROUTE = {
    "connection_id": "conn-e2e",
    "destination": {"connector_type": "iceberg", "config": {"catalog": "nessie", "warehouse": "s3://bench/wh"}},
    "dest_schema": "fusion_cdc",
    "dest_table": "orders",
    "primary_key": "_id",
    "transform_steps": (__import__("json").load(open(__import__("os").environ["STEPS_FILE"])) if __import__("os").environ.get("STEPS_FILE") else []),
    "source": {"source_id": SOURCE_ID},
}


class H(BaseHTTPRequestHandler):
    def _send(self, code, body):
        data = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        p = self.path
        if p.endswith("/sources"):
            return self._send(200, [SOURCE])
        if p.endswith("/routing"):
            return self._send(200, [])  # no legacy route: bridge path only
        if "/transform-route/" in p:
            return self._send(200, [ROUTE])
        return self._send(404, {})

    def do_POST(self):
        n = int(self.headers.get("Content-Length", 0))
        self.rfile.read(n)
        return self._send(200, {})

    def log_message(self, *a):
        pass


ThreadingHTTPServer(("0.0.0.0", int(sys.argv[1]) if len(sys.argv) > 1 else 18000), H).serve_forever()
