"""Keep DATA_DIR/deco.json fresh with the fake mesh, so no Deco is needed."""

import os
import sys
import time
from pathlib import Path

root = Path(__file__).resolve().parent.parent
sys.path[:0] = [str(root), str(root / "testdata")]
import fake_deco
import poller

while True:
    state = poller.snapshot(fake_deco.FakeDeco())
    poller.write_state(os.environ["DATA_DIR"] + "/deco.json", state)
    time.sleep(5)
