"""The finished configuration: every placeholder filled, and the same guards for both kinds of client."""
import os
import re
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

HERE = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(HERE))
import render  # noqa: E402

CONFIG = (HERE / "config.yaml").read_text(encoding="utf-8")
SETTINGS = {name: f"value-of-{name.lower()}-long" for name in re.findall(r"\$\{(?!file:)([^}:]+)\}", CONFIG)}
PASSWORD = 'canary-"${OIDC_ISSUER}"-0123'


def rendered(*changes: str, **env: str) -> str:
    with tempfile.TemporaryDirectory() as folder, mock.patch.dict(os.environ, {**SETTINGS, **env}, clear=True):
        target = os.path.join(folder, "config.yaml")
        render.main(str(HERE / "config.yaml"), target, *changes)
        return Path(target).read_text(encoding="utf-8")


class Render(unittest.TestCase):
    snowflake = str(HERE / "snowflake.yaml")

    def test_trino(self):
        text = rendered()
        self.assertIn("provider: oidc", text)
        self.assertNotIn("snowflakeHttp", text)
        self.assertEqual(set(render.blocks(text)), set(render.blocks(CONFIG)))

    def test_shortcuts_stand_in_front_of_trino_only_when_they_are_on(self):
        self.assertIn('endpoint: "http://trino:8080"', rendered())
        self.assertIn('endpoint: "http://shortcuts:8080"', rendered(SHORTCUTS_URL="http://shortcuts:8080"))
        self.assertIn("client=trino", rendered())

    def test_snowflake_keeps_the_guards_and_hooks(self):
        usual, changed = render.blocks(rendered()), render.blocks(rendered(self.snowflake, SNOWFLAKE_USERS='{"ana": "canary-0123456789"}'))
        self.assertEqual(set(usual), set(changed))
        for block in ("guardrails", "accessControl", "clusters", "clusterGroups", "catalogProvider", "translation"):
            self.assertEqual(usual[block].strip(), changed[block].strip(), block)
        self.assertIn('"groups": ["user:ana"]', changed["auth"])
        self.assertNotIn("oidc", changed["auth"])

    def test_a_password_is_not_read_as_a_placeholder(self):
        import json
        text = rendered(self.snowflake, SNOWFLAKE_USERS=json.dumps({"ana": PASSWORD}))
        self.assertIn(json.dumps(PASSWORD), text)

    def test_no_users_or_a_short_password(self):
        for users in ("", "{}", '{"ana": "short"}', '{"": "canary-0123456789"}'):
            with self.assertRaises(SystemExit) as stopped:
                rendered(self.snowflake, SNOWFLAKE_USERS=users)
            self.assertNotIn("short\"", str(stopped.exception))

    def test_regions_with_a_snowflake_client(self):
        """It names the region as its warehouse. The usual gateway asks for every query."""
        env = {"SQL_REGIONS": "eu=https://trino.eu.example.com,in=https://trino.in.example.com"}
        usual = render.blocks(rendered(**env))
        changed = render.blocks(rendered(self.snowflake, SNOWFLAKE_USERS='{"ana": "canary-0123456789"}', **env))
        self.assertIn("pythonScript", usual["routers"])
        self.assertNotIn("pythonScript", changed["routers"])
        self.assertIn("{trino-eu: trino-eu, TRINO-EU: trino-eu, trino-in: trino-in, TRINO-IN: trino-in}", changed["routers"])
        for block in ("clusters", "clusterGroups"):
            self.assertIn("trino-in", changed[block])
            self.assertEqual(usual[block].strip(), changed[block].strip(), block)


if __name__ == "__main__":
    unittest.main()
