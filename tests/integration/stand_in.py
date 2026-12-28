"""The smallest control plane a capture worker can run against: one source without tables."""
import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


class Plane:
    def __init__(self):
        self.reports, self.assigned = [], 0
        plane = self
        source = {"source_id": "s1", "connector_type": "mongodb", "host": "127.0.0.1", "port": 1, "database_name": "d", "username": "",
                  "password": "", "bank_id": "b", "tenant_id": "t", "first_load": True, "assigned_tables": []}

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *_):
                pass

            def answer(self, body):
                data = json.dumps(body).encode()
                self.send_response(200)
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def do_GET(self):
                assigned = self.path.split("?")[0].endswith("/sources")
                plane.assigned += assigned
                self.answer([source] if assigned else [])

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                if self.path.endswith("/capture-status"):
                    plane.reports.append(body)
                self.answer({})

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.server.server_port}"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def last(self, status: str):
        """The reason of the newest report, when it has this status."""
        return self.reports[-1]["reason"] if self.reports and self.reports[-1]["status"] == status else None

    def close(self) -> None:
        self.server.shutdown()
