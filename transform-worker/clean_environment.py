"""Takes the secrets out of the environment that the operating system shows of this process.

``/proc/self/environ`` holds what the process was started with, whatever it deletes later. So the worker
starts itself once more without the secrets and gets them through a pipe. This is the last wall: the engine
that runs customers' steps cannot open files at all (``sandbox.py``).
"""
from __future__ import annotations

import json
import os
import re
import sys
from typing import Dict, Mapping

_PIPE = "FUSION_SECRETS_FD"
_SECRET = re.compile(r"SECRET|PASSW|TOKEN|KEY|CREDENTIAL|REDIS_URL|DATABASE_URL|DSN", re.I)
_NOT_NEEDED = ("DATABASE_URL", "ENCRYPTION_KEY")  # older releases gave them to this worker
_FITS_IN_A_PIPE = 60_000


def without_secrets(environment: Mapping[str, str]) -> Dict[str, str]:
    """For a process that needs none of them."""
    return {name: value for name, value in environment.items() if not _SECRET.search(name)}


def hide_secrets() -> None:
    """Call it first, before other threads and connections exist. It returns in the second start only."""
    if _PIPE in os.environ:
        with os.fdopen(int(os.environ.pop(_PIPE)), "rb") as pipe:
            os.environ.update(json.loads(pipe.read()))
        return
    secrets = {name: value for name, value in os.environ.items() if _SECRET.search(name)}
    if not secrets:
        return
    left = without_secrets(os.environ)
    data = json.dumps({name: value for name, value in secrets.items() if name not in _NOT_NEEDED}).encode()
    if len(data) > _FITS_IN_A_PIPE:
        raise SystemExit("The secrets in the environment of this worker are longer than 60000 characters in all. Remove those that it does not need.")
    read, write = os.pipe()
    os.write(write, data)
    os.close(write)
    os.set_inheritable(read, True)
    sys.stdout.flush()
    os.execve(sys.executable, [sys.executable, *sys.orig_argv[1:]], {**left, _PIPE: str(read)})
