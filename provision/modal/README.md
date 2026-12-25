# Modal Cloud Runner (`runner-v1`)

Implements the [`runner-v1`](../../docs/runner-protocol.md) HTTP+JSON backend on Modal.

## Requirements

- Tested against `modal>=1.6.0` (uses `Sandbox.exec` stdin/stdout streaming rather than the removed `Sandbox.open` API).
- Python 3.12+ stdlib for local unit tests (`core.py`, `rates.py`, `test_core.py`).

[`docs/cloud.md`](../../docs/cloud.md) covers the function and sandbox modes, the cap and `box setup modal`, the supported way to deploy.
Function jobs have two retries (`max_retries=2`), and one restarted after a preemption adds `[box] restarted after preemption (attempt N)` to its log.

## Deploy & Test

Run local unit tests (stdlib only, no Modal account needed):

```sh
python3 -m py_compile provision/modal/*.py
python3 -m unittest discover -s provision/modal -p 'test_*.py' -v
```

Deploy to Modal (`modal>=1.6.0`):

```sh
modal deploy provision/modal/agent_box_runner.py
```

After a deploy, check it with box itself: `box run --host modal` with a passing and a failing command, `box job <id>`, `box cancel` on a running one, and `box hosts set modal --cap 0` to see a run refused, then set the cap back.
