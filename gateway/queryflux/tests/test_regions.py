"""Engines in other regions: how they get into the settings, and which one a query is sent to."""
import json
import os
import sys
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from unittest import mock

HERE = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(HERE), str(HERE / "guards")]
import by_region  # noqa: E402
import render  # noqa: E402

SECRETS = {name: "x" * 20 for name in ("GATEWAY_URL", "OIDC_ISSUER", "OIDC_JWKS_URL", "OIDC_AUDIENCE", "POLICYD_URL", "POLICYD_TOKEN",
                                       "QUERYFLUX_ADMIN_USER", "QUERYFLUX_ADMIN_PASSWORD", "DUCKDB_PASSWORD", "ICEBERG_REST_URI", "ICEBERG_WAREHOUSE")}


def rendered(**env):
    with tempfile.TemporaryDirectory() as folder, mock.patch.dict(os.environ, {**SECRETS, **env}, clear=True):
        render.main(str(HERE / "config.yaml"), folder + "/out")
        return Path(folder, "out").read_text()


class Settings(unittest.TestCase):
    def test_without_regions_nothing_changes(self):
        self.assertNotIn("pythonScript", rendered())
        self.assertEqual(rendered(), rendered(SQL_REGIONS=""))

    def test_an_engine_for_each_region(self):
        text = rendered(SQL_REGIONS="in=https://trino.in.example.com:8443/, us-2=http://trino-us:8080", SQL_REGION_IN_USER="q", SQL_REGION_IN_PASSWORD='a"b')
        self.assertIn('  trino-in:\n    engine: trino\n    enabled: true\n    endpoint: "https://trino.in.example.com:8443"\n    queryAuth: {type: impersonate}\n'
                      '    auth: {type: basic, username: "q", password: "a\\"b"}\n  trino-us-2:', text)
        self.assertIn("  trino-us-2: {enabled: true, maxRunningQueries: 20, members: [trino-us-2]}", text)
        self.assertLess(text.index("pythonScript"), text.index("type: header"))
        self.assertIn("def route(query, ctx)", text)

    def test_what_is_wrong_stops_the_start(self):
        for regions in ("in", "in=ftp://x", "In=https://x", "in=https://user:pw@x", 'in=https://x"', "in=https://a,in=https://b", "in=https://x/path"):
            with self.assertRaises(SystemExit, msg=regions):
                rendered(SQL_REGIONS=regions)
        with self.assertRaises(SystemExit):  # the password would travel unprotected
            rendered(SQL_REGIONS="in=http://x", SQL_REGION_IN_USER="q", SQL_REGION_IN_PASSWORD="p")


class Rules(BaseHTTPRequestHandler):
    asked, answer = [], "trino-in"

    def log_message(self, *_):
        pass

    def do_POST(self):
        Rules.asked.append((self.path, json.loads(self.rfile.read(int(self.headers["Content-Length"])))))
        body = json.dumps({"engine": Rules.answer, "reason": ""}).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


class Router(unittest.TestCase):
    def setUp(self):
        self.server = HTTPServer(("127.0.0.1", 0), Rules)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        env = {"POLICYD_URL": f"http://127.0.0.1:{self.server.server_port}", "POLICYD_TOKEN": "t", "SQL_REGIONS": "in=https://a,us=https://b"}
        patch = mock.patch.dict(os.environ, env)
        patch.start()
        self.addCleanup(patch.stop)
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        Rules.asked, Rules.answer = [], "trino-in"

    def test_the_engine_that_the_rules_name(self):
        self.assertEqual(by_region.route('with x as (select 1 from iceberg."In".People) select * from x join eu.b on true', {}), "trino-in")
        self.assertEqual(Rules.asked, [("/v1/queryflux/route", {"engines": ["trino", "trino-in", "trino-us"], "tables": ["eu.b", "in.people"]})])
        for answer in ("trino", "", None, "duckdb", "trino-other"):  # home, or nothing that is set up here
            Rules.answer = answer
            self.assertIsNone(by_region.route("select 1 from in.people", {}))

    def test_when_nobody_answers_the_usual_engine_gets_it(self):
        self.assertIsNone(by_region.route("select 1", {}))
        self.assertIsNone(by_region.route("this is no ( query", {}))
        self.assertEqual(Rules.asked, [])
        with mock.patch.dict(os.environ, {"POLICYD_URL": "http://127.0.0.1:9"}):
            self.assertIsNone(by_region.route("select 1 from in.people", {}))


if __name__ == "__main__":
    unittest.main()
