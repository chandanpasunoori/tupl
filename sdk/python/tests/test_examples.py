"""The examples run against a real server, so they can't rot."""

import os
import pathlib
import subprocess
import sys
from typing import Any


def test_quickstart(start: Any) -> None:
    s = start()
    path = pathlib.Path(__file__).parents[1] / "examples" / "quickstart.py"
    env = {**os.environ, "ZBAR_URL": s.url, "ZBAR_KEY": s.keys["admin"]}
    out = subprocess.run([sys.executable, str(path)], env=env, capture_output=True, text=True, check=True)
    assert out.stdout.splitlines() == [
        "alice can edit readme: True",
        "bob can edit readme: False",
        "carol can edit readme: False",
        "bob can view document:readme",
    ]
