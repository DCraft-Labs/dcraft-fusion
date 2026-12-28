"""The GitHub Action as GitHub runs it, with the real tool and the real API. Only GitHub itself is played."""
import json
import os
import subprocess
from pathlib import Path

import yaml

from tests.connect_live.test_command_line import FILES, SECRET, address, binary, dcraft, write  # noqa: F401

ACTION = Path(__file__).resolve().parents[3] / "action"
GH = """#!/usr/bin/env python3
import json, os, sys
kept = os.environ["GH_KEPT"]
said = json.load(open(kept)) if os.path.exists(kept) else []
if "--method" not in sys.argv:
    assert "--jq" in sys.argv
    print(*[i + 1 for i in range(len(said))], sep="\\n")
else:
    if os.environ.get("GH_REFUSES"):
        sys.exit("403")
    body = open(sys.argv[-1].split("@", 1)[1]).read()
    if "PATCH" in sys.argv:
        said[int(sys.argv[sys.argv.index("PATCH") + 1].rsplit("/", 1)[1]) - 1] = body
    else:
        said.append(body)
    json.dump(said, open(kept, "w"))
"""


def test_the_action(dcraft, binary, address, tmp_path, db):  # noqa: F811
    from app.models.auth import User
    from app.models.connection import Connection

    described = yaml.safe_load((ACTION / "action.yml").read_text())
    given = described["runs"]["steps"][0]["env"]
    assert "${{" not in described["runs"]["steps"][0]["run"]  # values must not become commands
    user = db.query(User).filter(User.is_superuser.is_(True)).first().username
    folder = tmp_path / "settings"
    write(folder, FILES)
    dcraft("apply", str(folder), "--yes", SHOP_PASSWORD="a-" + SECRET, COPY_PASSWORD="b-" + SECRET)
    db.query(Connection).update({"status": "active"})
    db.commit()
    conn = folder / "connections/shop.yaml"
    conn.write_text(conn.read_text().replace("state: draft", "state: running").replace("to_table: orders, keys: [id]", "to_table: orders, keys: [id, day]"))
    (tmp_path / "bin").mkdir()
    (tmp_path / "bin/gh").write_text(GH)
    (tmp_path / "bin/gh").chmod(0o755)
    runs = []

    def run(code=0, **change):
        runs.append(tmp_path / f"run{len(runs)}")
        runs[-1].mkdir()
        env = {"ACTION_FOLDER": str(ACTION), "DCRAFT_URL": address, "DCRAFT_USER": user, "DCRAFT_PASSWORD": SECRET + "-Login1", "FOLDER": str(folder), "IMAGE": "",
               "TOOL": str(binary), "STRICT": "false", "COMMENT": "true", "GH_TOKEN": "gh-" + SECRET, "PULL_REQUEST": "7", **change}
        assert set(env) - set(change) <= set(given)
        done = subprocess.run(["bash", str(ACTION / "check.sh")], capture_output=True, text=True, timeout=120, env={
            "PATH": f"{tmp_path / 'bin'}:{os.environ['PATH']}", "HOME": str(tmp_path), "GITHUB_REPOSITORY": "a/b", "GH_KEPT": str(tmp_path / "kept.json"),
            "GITHUB_OUTPUT": str(runs[-1] / "out"), "GITHUB_STEP_SUMMARY": str(runs[-1] / "summary"), **env})
        summary = (runs[-1] / "summary").read_text() if (runs[-1] / "summary").exists() else ""
        assert SECRET not in done.stdout + done.stderr + summary, "a secret was printed"
        assert done.returncode == code, done.stdout + done.stderr
        assert (runs[-1] / "out").read_text() == f"result={'failed' if code else 'passed'}\n"
        return done.stdout + summary

    assert "a person has to agree" in run()
    run(STRICT="true", code=1)
    comments = json.loads((tmp_path / "kept.json").read_text())
    assert len(comments) == 1 and "The check failed" in comments[0]  # the second run changed the comment of the first
    assert "pull-requests: write" in run(GH_REFUSES="1")
    assert "forks" in run(DCRAFT_PASSWORD="", code=1)
    assert "no folder" in run(FOLDER="/nowhere", code=1)
    assert "Enter image or tool" in run(TOOL="", code=1)
    conn.write_text(conn.read_text().replace("source: shop", "source: nobody"))
    assert "cannot change: use another name" in run(code=1)
    dcraft("export", str(tmp_path / "after"))
    assert "day" not in (tmp_path / "after/connections/shop-to-copy.yaml").read_text()  # a check saves nothing
