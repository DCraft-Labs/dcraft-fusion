"""Speaks as much of PostgreSQL's protocol as the test needs, and runs the statements in a real DuckDB.

Every session has its own transaction. Errors have no useful code, because MotherDuck does not document any.
It refuses what the documentation says that the endpoint of MotherDuck does not know.
"""
import re
import socketserver
import struct

import duckdb

DB = duckdb.connect(":memory:")
REFUSED = re.compile(r"\s*(SET|INSTALL|LOAD|COPY|CREATE\s+(OR\s+REPLACE\s+)?(TEMP|SECRET)|SAVEPOINT|ATTACH)\b", re.I)


def message(kind, body=b""):
    return kind + struct.pack("!I", len(body) + 4) + body


class Session(socketserver.StreamRequestHandler):
    def handle(self):
        size, code = struct.unpack("!II", self.rfile.read(8))
        self.rfile.read(size - 8)
        if code != 196608:
            return
        self.wfile.write(message(b"R", struct.pack("!I", 0)) + message(b"Z", b"I"))
        con = DB.cursor()
        while True:
            kind = self.rfile.read(1)
            if kind in (b"", b"X"):
                con.close()  # rolls back
                return
            body = self.rfile.read(struct.unpack("!I", self.rfile.read(4))[0] - 4)
            if kind == b"Q":
                self.run(con, body[:-1].decode())

    def run(self, con, sql):
        try:
            if REFUSED.match(sql):
                raise duckdb.NotImplementedException("this statement is not supported on the PostgreSQL endpoint")
            con.execute(sql.replace("'s3://b/", "'/batches/"))
            names = [d[0] for d in con.description or []]
            out = [message(b"T", struct.pack("!H", len(names)) + b"".join(n.encode() + b"\0" + struct.pack("!IHIhih", 0, 0, 25, -1, -1, 0) for n in names))]
            while rows := con.fetchmany(1000) if names else []:
                for row in rows:
                    cells = [None if v is None else str(v).encode() for v in row]
                    out.append(message(b"D", struct.pack("!H", len(cells)) + b"".join(struct.pack("!i", -1) if c is None else struct.pack("!i", len(c)) + c for c in cells)))
            self.wfile.write(b"".join(out) + message(b"C", b"OK\0") + message(b"Z", b"I"))
        except duckdb.Error as e:
            text = f"SERROR\0CXX000\0M{type(e).__name__}: {e}\0\0".encode()
            self.wfile.write(message(b"E", text) + message(b"Z", b"I"))


class Server(socketserver.ThreadingTCPServer):
    allow_reuse_address = daemon_threads = True


Server(("0.0.0.0", 5432), Session).serve_forever()
