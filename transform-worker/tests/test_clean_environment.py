"""The environment that the operating system shows of the worker holds no secrets, and the worker still has them."""
import os
import subprocess
import sys
from pathlib import Path

CANARY = "CANARY-SECRET-77"
PROGRAM = """
import os
from clean_environment import hide_secrets
hide_secrets()
shown = open("/proc/self/environ").read() if os.path.exists("/proc/self/environ") else ""
print(os.environ["WORKER_SHARED_SECRET"] == %r, os.environ["REDIS_URL"].startswith("redis://"), "DATABASE_URL" in os.environ,
      os.environ["WORKER_ID"], "FUSION_SECRETS_FD" in os.environ, "CANARY" in shown, os.getpid())
""" % CANARY


def test_no_secret_is_left():
    folder = str(Path(__file__).resolve().parents[1])
    env = {"PATH": os.environ.get("PATH", ""), "PYTHONPATH": folder, "WORKER_ID": "w", "WORKER_SHARED_SECRET": CANARY, "REDIS_URL": f"redis://:{CANARY}@x/0",
           "DATABASE_URL": f"postgresql://u:{CANARY}@x/y"}
    process = subprocess.Popen([sys.executable, "-c", PROGRAM], env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    out, err = process.communicate(timeout=30)
    assert out.split() == ["True", "True", "False", "w", "False", "False", str(process.pid)], err.replace(CANARY, "SECRET")
