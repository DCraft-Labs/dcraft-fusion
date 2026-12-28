"""The Terraform provider against the real API. The Go test does what Terraform does, over its protocol."""
import os
import shutil
import subprocess
from pathlib import Path

import pytest

from tests.connect_live.test_command_line import address  # noqa: F401  the API on a port

PROVIDER = Path(__file__).resolve().parents[3] / "terraform"


@pytest.mark.skipif(shutil.which("go") is None, reason="needs Go")
def test_the_provider_keeps_an_installation(address, world, db):  # noqa: F811
    from app.auth.password import hash_password
    from app.models.auth import User

    user = db.query(User).filter(User.is_superuser.is_(True)).first()
    user.password_hash = hash_password("Only-for-this-test-1")
    db.commit()
    done = subprocess.run(["go", "test", "./internal/provider", "-run", "TestLive", "-count=1"], cwd=PROVIDER, capture_output=True, text=True, timeout=600,
                          env={**os.environ, "LIVE_DCRAFT_URL": address, "LIVE_DCRAFT_USER": user.username, "LIVE_DCRAFT_PASSWORD": "Only-for-this-test-1"})
    assert done.returncode == 0 and "no tests to run" not in done.stdout, done.stdout[-6000:] + done.stderr[-2000:]
