"""Vendors played on this computer. Their answers follow the same documents as the fakes of the Go tests."""
import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit


class Request:
    def __init__(self, handler, body):
        self.method, self.headers, self.raw = handler.command, handler.headers, body
        at = urlsplit(handler.path)
        self.path, self.query = at.path, {k: v[0] for k, v in parse_qs(at.query).items()}

    @property
    def json(self):
        return json.loads(self.raw or b"{}")


class Vendor:
    """``routes``: the longest beginning of the path that fits answers. An answer is JSON, or (status, JSON, headers)."""

    def __init__(self):
        self.routes, self.missed = {"/v1/embeddings": self._embed}, []
        outer = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def answer(self):
                request = Request(self, self.rfile.read(int(self.headers.get("Content-Length") or 0)))
                fits = [p for p in outer.routes if request.path.startswith(p)]
                out = outer.routes[max(fits, key=len)](request) if fits else None
                if out is None:
                    outer.missed.append(f"{request.method} {self.path}")
                    out = (404, {"message": "not found"}, {})
                status, body, headers = out if isinstance(out, tuple) else (200, out, {})
                raw = json.dumps(body).encode()
                self.send_response(status)
                for key, value in {"Content-Type": "application/json", "Content-Length": str(len(raw)), **headers}.items():
                    self.send_header(key, value)
                self.end_headers()
                self.wfile.write(raw)

            do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = answer

            def log_message(self, *args):
                pass

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.server.server_port}"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def close(self):
        self.server.shutdown()
        self.server.server_close()

    @staticmethod
    def _embed(request):
        given = request.json["input"]
        return {"data": [{"index": i, "embedding": [1.0, float(i % 3), 0.5, 0.25]} for i in range(len(given))], "model": "m", "usage": {}}
