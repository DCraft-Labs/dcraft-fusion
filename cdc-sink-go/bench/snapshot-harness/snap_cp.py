"""Private fake control plane for the snapshot tests: db snap_test, collection orders, conn-snap."""
import json, os, sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
PORT = int(sys.argv[1]); MONGO_PORT = int(sys.argv[2]); HOST = sys.argv[3]
SID = "aaaaaaaa-1111-2222-3333-snap00000001"
SOURCE = {"source_id": SID, "connector_type": "mongodb", "host": HOST, "port": MONGO_PORT, "database_name": "snap_test",
          "username": "", "password": "", "bank_id": "bank1", "tenant_id": "tenant1",
          "assigned_tables": [] if os.environ.get("SNAP_ALL") else [{"schema_name": "snap_test", "table_name": "orders"}], "auth_source": None}
ROUTE = {"connection_id": "conn-snap", "destination": {"connector_type": "iceberg", "config": {"catalog": "nessie", "warehouse": "s3://bench/wh"}},
         "dest_schema": "fusion_cdc", "dest_table": "orders", "primary_key": "_id", "transform_steps": [], "source": {"source_id": SID}}
class H(BaseHTTPRequestHandler):
    def _send(self, code, body):
        d = json.dumps(body).encode(); self.send_response(code); self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(d))); self.end_headers(); self.wfile.write(d)
    def do_GET(self):
        p = self.path
        if p.endswith("/sources"): return self._send(200, [SOURCE])
        if p.endswith("/routing"): return self._send(200, [])
        if "/transform-route/" in p: return self._send(200, [dict(ROUTE, dest_table=p.rsplit("/", 1)[1])])
        return self._send(404, {})
    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", 0))); return self._send(200, {})
    def log_message(self, *a): pass
ThreadingHTTPServer(("127.0.0.1", PORT), H).serve_forever()
