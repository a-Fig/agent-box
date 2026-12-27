"""Unit tests for runner-v1 protocol logic, sizing, cost math, and golden fixtures."""

from __future__ import annotations

import ast
import base64
from datetime import datetime, timedelta, timezone
import io
import json
import os
import re
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
import tempfile
import types
import unittest
from unittest import mock

MODAL_DIR = Path(__file__).resolve().parent
FIXTURES_DIR = MODAL_DIR.parent.parent / "docs" / "protocol" / "runner-v1"

if str(MODAL_DIR) not in sys.path:
    sys.path.insert(0, str(MODAL_DIR))

import core  # noqa: E402
import rates  # noqa: E402


def _load_fixture(name: str) -> dict:
    return json.loads((FIXTURES_DIR / name).read_text(encoding="utf-8"))


class StdlibAndStaticSafetyTest(unittest.TestCase):
    def test_no_modal_import_in_core_or_rates(self) -> None:
        self.assertNotIn("modal", sys.modules)

    def test_runner_has_no_postponed_annotations_local_import_hazard(self) -> None:
        """Prevent P0 FastAPI startup bug: future annotations + function-local FastAPI imports."""
        src = (MODAL_DIR / "agent_box_runner.py").read_text(encoding="utf-8")
        tree = ast.parse(src)
        has_future_annotations = any(
            isinstance(node, ast.ImportFrom)
            and node.module == "__future__"
            and any(alias.name == "annotations" for alias in node.names)
            for node in tree.body
        )
        self.assertFalse(
            has_future_annotations,
            "agent_box_runner.py must not enable `from __future__ import annotations` "
            "because FastAPI resolves stringified route annotations in module globals.",
        )

        fn_map = {n.name: n for n in tree.body if isinstance(n, ast.FunctionDef)}
        # The one web container takes requests concurrently, so a long-poll can't hold up a cancel,
        # pause or stop.
        web = fn_map["web_app"]
        decorators = [ast.get_source_segment(src, d) or "" for d in web.decorator_list]
        self.assertTrue(any(d.startswith("modal.concurrent(") for d in decorators), decorators)
        self.assertTrue(any("max_containers=1" in d for d in decorators), decorators)

        # Ensure sandbox creation never mounts the shared writable /jobs volume and never uses Sandbox.open.
        self.assertNotIn("sb.open(", src)
        self.assertNotIn(".open(\"/tmp/", src)
        for node in ast.walk(tree):
            if (
                isinstance(node, ast.Call)
                and isinstance(node.func, ast.Attribute)
                and node.func.attr == "create"
            ):
                src_seg = ast.get_source_segment(src, node) or ""
                if "Sandbox.create" in src_seg:
                    self.assertNotIn("volumes", src_seg)

    def test_app_factory_with_stubbed_modal_when_fastapi_available(self) -> None:
        try:
            import fastapi  # noqa: F401
        except ImportError:
            self.skipTest("fastapi not installed in stdlib-only environment")

        fake_modal = types.ModuleType("modal")

        class _Dummy:
            def __init__(self, *args, **kwargs):
                pass

            def __getattr__(self, _name):
                return lambda *a, **kw: self

        class _App(_Dummy):
            def function(self, *args, **kwargs):
                return lambda fn: fn

        fake_modal.App = _App
        fake_modal.Volume = type("Volume", (), {"from_name": staticmethod(lambda *a, **kw: _Dummy())})
        fake_modal.Dict = type("Dict", (), {"from_name": staticmethod(lambda *a, **kw: _Dummy())})
        fake_modal.Image = type("Image", (), {"debian_slim": staticmethod(lambda *a, **kw: _Dummy())})
        fake_modal.Retries = _Dummy
        fake_modal.asgi_app = lambda *a, **kw: (lambda fn: fn)
        fake_modal.concurrent = lambda *a, **kw: (lambda fn: fn)

        prev = sys.modules.get("modal")
        sys.modules["modal"] = fake_modal
        try:
            import importlib

            runner = importlib.import_module("agent_box_runner")
            api = runner.app_factory(backend=object())
            paths = {r.path for r in api.routes}
            self.assertIn("/v1/probe", paths)
            self.assertIn("/v1/jobs", paths)
            self.assertIn("/v1/jobs/{job_id}/file", paths)
            self._stop_and_cancel_wait_for_a_submission(runner)
            self._history_answers_what_the_volume_has(runner)
            self._a_repeated_submission_gets_the_first_ones_job(runner)
            self._query_numbers_are_checked_and_capped(runner)
            self._a_busy_volume_hides_no_jobs_or_spend(runner)
            self._the_web_container_bills_its_uptime(runner)
        finally:
            if prev is None:
                sys.modules.pop("modal", None)
            else:
                sys.modules["modal"] = prev
            sys.modules.pop("agent_box_runner", None)


    def _stop_and_cancel_wait_for_a_submission(self, runner) -> None:
        import asyncio

        cancelled = []
        backend = types.SimpleNamespace(
            load_state=lambda newest=0: {"config": {}, "jobs": {"a": {"id": "a", "state": "queued"}}},
            get_job=lambda job_id: {"id": job_id, "state": "queued"},
            cancel_job=lambda job_id, rec: cancelled.append(job_id),
        )

        async def stop_during_a_submission() -> None:
            lock = asyncio.Lock()
            api = runner.app_factory(backend=backend, admission_lock=lock)
            routes = {r.path: r.endpoint for r in api.routes}
            async with lock:  # held by a submission
                calls = [asyncio.create_task(routes["/v1/stop"]())]
                calls.append(asyncio.create_task(routes["/v1/jobs/{job_id}/cancel"]("b")))
                await asyncio.sleep(0.05)
                self.assertEqual(cancelled, [])
            await asyncio.gather(*calls)
            self.assertEqual(sorted(cancelled), ["a", "b"])

        asyncio.run(stop_during_a_submission())

    def _history_answers_what_the_volume_has(self, runner) -> None:
        import asyncio

        commits = ["1" * 40, "2" * 40]
        backend = types.SimpleNamespace(history_has=lambda key, asked: asked[1:] if key == "ab" * 32 else [])
        api = runner.app_factory(backend=backend)
        ask = next(r.endpoint for r in api.routes if r.path == "/v1/history")

        def post(body: object) -> tuple[int, dict]:
            async def read() -> object:
                return body

            res = asyncio.run(ask(types.SimpleNamespace(json=read)))
            return res.status_code, json.loads(res.body)

        self.assertEqual(post({"key": "ab" * 32, "commits": commits}), (200, {"have": commits[1:]}))
        self.assertEqual(post({"key": "nope", "commits": commits})[0], 400)

        # The real backend, with a Volume that has nothing yet.
        with tempfile.TemporaryDirectory() as empty, mock.patch.object(runner, "JOBS_MOUNT", empty):
            self.assertEqual(runner.ModalBackend().history_has("ab" * 32, commits), [])

    def _a_repeated_submission_gets_the_first_ones_job(self, runner) -> None:
        import asyncio

        spec = {**_load_fixture("job-spec.json"), "timeoutSec": 900}
        store: dict = {}

        def write_bundle_and_spawn(norm: dict, _bundle: bytes) -> None:
            store[core.job_entry_key(norm["id"])] = core.new_job_record(norm)

        backend = types.SimpleNamespace(
            load_state=lambda newest=0: core.snapshot_dict_state(store),
            get_job=lambda job_id: store.get(core.job_entry_key(job_id)),
            write_bundle_and_spawn=write_bundle_and_spawn,
        )
        api = runner.app_factory(backend=backend, admission_lock=asyncio.Lock())
        submit = next(r.endpoint for r in api.routes if r.path == "/v1/jobs" and "POST" in r.methods)

        async def form() -> dict:
            return {"spec": json.dumps(spec), "bundle": b"pack"}

        first = asyncio.run(submit(types.SimpleNamespace(form=form)))
        self.assertEqual((first.status_code, json.loads(first.body)), (201, _load_fixture("job-queued.json")))

        # A limit the job is now over, and a pause: the same ID still gets its job.
        store["config"] = {**core.DEFAULT_CONFIG, "maxTimeoutSec": 60}
        store["paused"] = True
        second = asyncio.run(submit(types.SimpleNamespace(form=form)))
        body = json.loads(second.body)
        self.assertEqual((second.status_code, body["id"], body["state"]), (200, spec["id"], "queued"))

    def _query_numbers_are_checked_and_capped(self, runner) -> None:
        import asyncio

        asked = []

        def load_state(newest: int = 0) -> dict:
            asked.append(newest)
            return {"config": {}, "jobs": {}}

        api = runner.app_factory(backend=types.SimpleNamespace(load_state=load_state))

        def get(path: str, query: str) -> tuple[int, dict]:
            sent = []

            async def receive() -> dict:
                return {"type": "http.request", "body": b"", "more_body": False}

            async def send(message: dict) -> None:
                sent.append(message)

            scope = {"type": "http", "method": "GET", "path": path, "query_string": query.encode(), "headers": []}
            asyncio.run(api(scope, receive, send))
            return sent[0]["status"], json.loads(b"".join(m.get("body", b"") for m in sent))

        job = "/v1/jobs/a.20261127-150000-0001"
        for path, query in (
            ("/v1/jobs", "limit=abc"),
            ("/v1/jobs", "limit=0"),
            (job, "wait=-1"),
            (job + "/log", "offset="),
            (job + "/log", "limit=1.5"),
        ):
            status, body = get(path, query)
            self.assertEqual((status, body["error"]), (400, "invalid"), (path, query))
        self.assertEqual(get("/v1/jobs", "limit=500"), (200, {"jobs": []}))
        self.assertEqual(get("/v1/jobs", ""), (200, {"jobs": []}))
        self.assertEqual(asked, [core.MAX_LIST_LIMIT, core.DEFAULT_LIST_LIMIT])

    def _the_web_container_bills_its_uptime(self, runner) -> None:
        rate = core.function_cost_usd(core.WEB_CPU_CORES, core.WEB_MEMORY_LIMIT_MIB, 1.0)
        boot = datetime(2026, 12, 31, 23, 50, 0, tzinfo=timezone.utc)
        clock = [boot]
        ticks = iter([boot + timedelta(minutes=9), boot + timedelta(minutes=12)])
        real_now = core.utc_now
        loops = []

        def sleep(_sec: float) -> None:
            clock[0] = next(ticks)  # StopIteration ends the loop

        runner.state_dict = {}
        with tempfile.TemporaryDirectory() as costs, mock.patch.object(
            core, "utc_now", lambda now=None: real_now(now or clock[0])
        ):
            runner.COSTS_DIR = costs
            with mock.patch.object(
                runner.threading, "Thread", lambda target, **_: types.SimpleNamespace(start=lambda: loops.append(target))
            ):
                runner._bill_web_container()
            with mock.patch.object(runner.time, "sleep", sleep), self.assertRaises(StopIteration):
                loops[0]()
            # Each month has its own part, counted with the boot and two ticks ahead.
            for month, sec in (("2026-12", 540 + 150), ("2027-01", 120 + 150)):
                key = core.cost_entry_key(month, runner._WEB_COST_ID)
                self.assertAlmostEqual(runner.state_dict[key], rate * sec, places=6)
                self.assertEqual(core.read_monthly_costs(costs, month), {key: runner.state_dict[key]})

    def _a_busy_volume_hides_no_jobs_or_spend(self, runner) -> None:
        month = core.month_key()
        runner.state_dict = {
            "config": {**core.DEFAULT_CONFIG, "capUSD": 5.0},
            "job:a.20261127-150000-0001": {"id": "a.20261127-150000-0001", "state": "running"},
            core.cost_entry_key(month, "b.20261127-150000-0002"): 6.0,
        }
        runner.VOLUME_LOCK_WAIT_SEC = 0.01
        with tempfile.TemporaryDirectory() as empty:  # as the mount looks during a reload
            runner.JOBS_MOUNT, runner.COSTS_DIR = empty, os.path.join(empty, "_costs")
            with runner._VOLUME_LOCK:
                state = runner.ModalBackend().load_state()
        self.assertEqual(core.count_active_jobs(state), 1)
        self.assertEqual(core.check_admission(state)[1:3], (402, "budget"))


class HistoryTest(unittest.TestCase):
    """Bundles as box makes them, real git and all (#876)."""

    def setUp(self) -> None:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.work = self.root / "work"
        self.git("init", "-q", str(self.work), cwd=self.root)
        self.history = core.history_path(self.root / "jobs", "ab" * 32)
        patch = mock.patch.object(core, "HISTORY_MIN_BYTES", 0)
        patch.start()
        self.addCleanup(patch.stop)

    def git(self, *args: str, cwd: Path | None = None) -> str:
        who = ["-c", "user.name=t", "-c", "user.email=t@example.com"]
        done = subprocess.run(["git", *who, *args], cwd=cwd or self.work, check=True, capture_output=True, text=True)
        return done.stdout.strip()

    def commit(self, text: str) -> str:
        (self.work / "a.txt").write_text(text)
        self.git("add", "-A")
        self.git("commit", "-qm", text)
        return self.git("rev-parse", "HEAD")

    def bundle(self, *without: str, parent: bool = True) -> Path:
        """A snapshot of HEAD's tree with one more file, less the commits in `without`."""
        (self.work / "new.txt").write_text("new")
        self.git("add", "-A")
        parents = ["-p", "HEAD"] if parent else []
        snapshot = self.git("commit-tree", self.git("write-tree"), "-m", "snapshot", *parents)
        self.git("rm", "-qf", "--cached", "new.txt")
        self.git("update-ref", "refs/agent-box/x", snapshot)
        path = self.root / "job.bundle"
        self.git("bundle", "create", "-q", str(path), "refs/agent-box/x", *(f"^{c}" for c in without))
        return path

    def checkout(self, bundle: Path) -> tuple[str, int]:
        """What a job's checkout, which has no history, gets from the bundle: a.txt and its commits."""
        dest = Path(tempfile.mkdtemp(dir=self.root))
        self.git("init", "-q", str(dest))
        self.git("fetch", "-q", str(bundle), "refs/agent-box/x", cwd=dest)
        self.git("checkout", "-q", "-f", "FETCH_HEAD", cwd=dest)
        self.assertEqual((dest / "new.txt").read_text(), "new")
        return (dest / "a.txt").read_text(), int(self.git("rev-list", "--count", "HEAD", cwd=dest))

    def test_a_bundle_gets_back_the_commits_left_out(self) -> None:
        one = self.commit("one")
        two = self.commit("two")
        self.assertEqual(core.history_has(self.history, [one]), [])
        bundle = self.bundle()
        core.fill_bundle(bundle, self.history, "x")
        self.assertEqual(self.checkout(bundle), ("two", 3))
        three = self.commit("three")
        # Not the snapshot: only commits of the worktree's branch.
        snapshot = self.git("rev-parse", "refs/agent-box/x")
        self.assertEqual(core.history_has(self.history, [snapshot, three, two, one]), [two, one])

        bundle = self.bundle(two)
        with self.assertRaises(subprocess.CalledProcessError):
            self.checkout(bundle)
        core.fill_bundle(bundle, self.history, "x")
        self.assertEqual(self.checkout(bundle), ("three", 4))
        self.assertEqual(core.history_has(self.history, [three]), [three])

        bundle = self.bundle(three)  # nothing to add this time
        core.fill_bundle(bundle, self.history, "x")
        self.assertEqual(self.checkout(bundle), ("three", 4))

    def test_a_small_bundle_adds_nothing(self) -> None:
        one = self.commit("one")
        bundle = self.bundle()
        core.HISTORY_MIN_BYTES = 1 << 20  # setUp's patch puts it back
        core.fill_bundle(bundle, self.history, "x")
        self.assertFalse(self.history.exists())
        self.assertEqual(self.checkout(bundle), ("one", 2))
        self.assertEqual(core.history_has(self.history, [one]), [])

    def test_a_snapshot_without_history_adds_nothing(self) -> None:
        self.commit("one")
        bundle = self.bundle(parent=False)
        core.fill_bundle(bundle, self.history, "x")
        self.assertFalse(self.history.exists())
        self.assertEqual(self.checkout(bundle), ("one", 1))

    def test_a_history_deleted_since_box_asked_fails_the_job(self) -> None:
        one = self.commit("one")
        self.commit("two")
        with self.assertRaisesRegex(RuntimeError, "no longer has the commits box left out; run it again"):
            core.fill_bundle(self.bundle(one), self.history, "x")

    def test_a_history_that_cant_be_written_leaves_the_job_alone(self) -> None:
        self.commit("one")
        self.history.parent.parent.mkdir()
        self.history.parent.write_text("a file where the folder goes")
        bundle = self.bundle()
        with mock.patch("sys.stderr"):
            core.fill_bundle(bundle, self.history, "x")
        self.assertEqual(self.checkout(bundle), ("one", 2))

    def test_a_file_that_is_no_bundle_is_left_to_the_checkout(self) -> None:
        bundle = self.root / "job.bundle"
        bundle.write_bytes(b"pack")
        core.fill_bundle(bundle, self.history, "x")
        self.assertEqual(bundle.read_bytes(), b"pack")

    def test_the_key_and_the_commits_are_checked(self) -> None:
        good = {"key": "ab" * 32, "commits": ["0" * 40]}
        self.assertTrue(core.valid_history_ask(good))
        for bad in (
            None,
            {**good, "key": "../" + "a" * 61},
            {**good, "key": "ab" * 32 + "\n"},
            {**good, "commits": []},
            {**good, "commits": ["HEAD"]},
            {**good, "commits": ["0" * 40] * (core.MAX_HISTORY_ASK + 1)},
        ):
            self.assertFalse(core.valid_history_ask(bad), bad)
        spec = _load_fixture("job-spec.json")
        self.assertEqual(core.validate_spec(spec)[4]["historyKey"], "")
        self.assertEqual(core.validate_spec({**spec, "historyKey": good["key"]})[4]["historyKey"], good["key"])
        self.assertFalse(core.validate_spec({**spec, "historyKey": "../x"})[0])


class GoldenFixturesTest(unittest.TestCase):
    def test_probe_fixture_schema(self) -> None:
        fixture = _load_fixture("probe.json")
        now = datetime(2026, 11, 27, 15, 10, 0, tzinfo=timezone.utc)
        state = {
            "config": dict(core.DEFAULT_CONFIG),
            "paused": False,
            "jobs": {
                "a.20261127-150000-1111": {
                    "id": "a.20261127-150000-1111",
                    "state": "running",
                    "size": "medium",
                    "mode": "function",
                    "startedAt": "2026-11-27T15:09:40Z",
                },
                "b.20261127-150001-2222": {
                    "id": "b.20261127-150001-2222",
                    "state": "queued",
                    "size": "small",
                    "mode": "function",
                },
            },
            "costs": {"cost:2026-11:prev": 3.12},
        }
        got = core.build_probe_response(state, now=now)
        self.assertEqual(set(got.keys()), set(fixture.keys()))
        self.assertEqual(set(got["budget"].keys()), set(fixture["budget"].keys()))
        self.assertEqual(got["protocol"], fixture["protocol"])
        self.assertEqual(got["sizes"], fixture["sizes"])
        self.assertEqual(got["running"], 2)
        self.assertEqual(got["budget"]["month"], "2026-11")
        self.assertEqual(got["budget"]["spentUSD"], 3.12)

    def test_job_spec_and_queued_fixtures(self) -> None:
        spec_fx = _load_fixture("job-spec.json")
        queued_fx = _load_fixture("job-queued.json")
        ok, _, _, msg, norm = core.validate_spec(spec_fx)
        self.assertTrue(ok, msg)
        rec = core.new_job_record(norm)
        self.assertEqual({k: rec[k] for k in queued_fx}, queued_fx)

    def test_job_done_and_job_list_fixtures_schema(self) -> None:
        done_fx = _load_fixture("job-done.json")
        list_fx = _load_fixture("job-list.json")
        now = datetime(2026, 11, 27, 15, 5, 12, tzinfo=timezone.utc)
        job = {
            "id": done_fx["id"],
            "state": "done",
            "exit": 0,
            "attempt": 1,
            "startedAt": "2026-11-27T15:04:08Z",
            "endedAt": "2026-11-27T15:05:12Z",
            "logBytes": 1842,
            "tail": done_fx["tail"],
            "mode": "function",
            "cost": {"usd": 0.012, "cpuSec": 64.0, "gpuSec": 0},
        }
        state = {"config": dict(core.DEFAULT_CONFIG), "jobs": {job["id"]: job}, "costs": {"cost:2026-11:j": 3.132}}
        got = core.build_job_response(job, state, now=now)
        self.assertEqual(set(got.keys()), set(done_fx.keys()))
        self.assertEqual(set(got["cost"].keys()), set(done_fx["cost"].keys()))
        self.assertEqual(set(got["budget"].keys()), set(done_fx["budget"].keys()))
        self.assertEqual(set(got.keys()), set(list_fx["jobs"][0].keys()))

    def test_log_chunk_fixture_exact_match(self) -> None:
        fixture = _load_fixture("log-chunk.json")
        tail_bytes = fixture["data"].encode("utf-8")
        prefix_len = fixture["logBytes"] - len(tail_bytes)
        got = core.build_log_chunk(tail_bytes, offset=prefix_len, stopped=True, total_bytes=fixture["logBytes"])
        self.assertEqual(got, fixture)

    def test_config_fixture(self) -> None:
        fixture = _load_fixture("config.json")
        ok, status, err, msg, merged = core.validate_config_update(core.DEFAULT_CONFIG, fixture)
        self.assertTrue(ok, (status, err, msg))
        self.assertEqual(core.public_config(merged), fixture)

    def test_error_envelopes_match_fixtures(self) -> None:
        paused_fx = _load_fixture("error-paused.json")
        budget_fx = _load_fixture("error-budget.json")
        busy_fx = _load_fixture("error-busy.json")

        now = datetime(2026, 11, 27, 15, 0, 0, tzinfo=timezone.utc)

        ok, status, code, msg = core.check_admission({"paused": True, "config": core.DEFAULT_CONFIG}, now)
        self.assertFalse(ok)
        self.assertEqual(status, 423)
        self.assertEqual(core.error_envelope(code, msg), paused_fx)

        ok, status, code, msg = core.check_admission(
            {"paused": False, "config": core.DEFAULT_CONFIG, "costs": {"cost:2026-11:prev": 25.0}},
            now,
        )
        self.assertFalse(ok)
        self.assertEqual(status, 402)
        self.assertEqual(core.error_envelope(code, msg), budget_fx)

        ok, status, code, msg = core.check_admission(
            {"paused": False, "config": core.DEFAULT_CONFIG, "jobs": {n: {"id": n, "state": "queued"} for n in "abcd"}},
            now,
        )
        self.assertFalse(ok)
        self.assertEqual(status, 409)
        self.assertEqual(core.error_envelope(code, msg), busy_fx)


class SizingAndCostTest(unittest.TestCase):
    def test_function_and_sandbox_cost_math(self) -> None:
        fn_cost = core.estimate_job_cost("medium", 100.0, mode="function")
        # A Function's container is billed from its boot to the end of its scaledown window (#362).
        fn_sec = 100.0 + core.CONTAINER_BOOT_SEC + core.SCALEDOWN_SEC
        # Memory is counted at its limit, JOB_MEMORY_LIMIT_FACTOR times the size's.
        mem_gib = 4 * core.JOB_MEMORY_LIMIT_FACTOR
        expected_fn = round(4.0 * fn_sec * rates.CPU_CORE_SEC_USD + mem_gib * fn_sec * rates.MEM_GIB_SEC_USD, 6)
        self.assertEqual(fn_cost["usd"], expected_fn)
        self.assertEqual(fn_cost["cpuSec"], 400.0)
        self.assertEqual(fn_cost["gpuSec"], 0)

        sb_cost = core.estimate_job_cost("medium", 100.0, mode="sandbox")
        # A sandbox is billed from its boot and terminated at the end, and the job also bills its
        # supervisor Function, from a minute before the job to its scaledown (#362).
        sb_sec = 100.0 + core.CONTAINER_BOOT_SEC
        supervisor = core.function_cost_usd(core.SUPERVISOR_CPU_CORES, core.SUPERVISOR_MEMORY_LIMIT_MIB, 220.0)
        self.assertGreater(supervisor, 0)
        expected_sb = (4.0 * rates.CPU_CORE_SEC_USD + mem_gib * rates.MEM_GIB_SEC_USD) * sb_sec * 3.0 + supervisor
        self.assertAlmostEqual(sb_cost["usd"], round(expected_sb, 6), places=6)
        self.assertEqual(sb_cost["cpuSec"], 400.0)
        self.assertEqual(sb_cost["gpuSec"], 0)

    def test_gpu_rates_1x_in_both_modes(self) -> None:
        fn = core.estimate_job_cost("gpu", 60.0, mode="function")
        sb = core.estimate_job_cost("gpu", 60.0, mode="sandbox")
        per_sec = 6.0 * rates.CPU_CORE_SEC_USD + 8 * core.JOB_MEMORY_LIMIT_FACTOR * rates.MEM_GIB_SEC_USD
        fn_sec = 60.0 + core.CONTAINER_BOOT_SEC + core.SCALEDOWN_SEC
        sb_sec = 60.0 + core.CONTAINER_BOOT_SEC
        self.assertAlmostEqual(fn["usd"], per_sec * fn_sec + rates.GPU_SEC_USD * fn_sec, places=5)
        supervisor = core.function_cost_usd(core.SUPERVISOR_CPU_CORES, core.SUPERVISOR_MEMORY_LIMIT_MIB, 180.0)
        self.assertAlmostEqual(sb["usd"], per_sec * sb_sec * 3.0 + rates.GPU_SEC_USD * sb_sec + supervisor, places=5)
        self.assertEqual(fn["gpuSec"], 60.0)
        self.assertEqual(sb["gpuSec"], 60.0)

    def _metered(self, size: str, readings: list, earlier: dict | None = None) -> dict | None:
        """JobMeter's totals over (seconds, CPU seconds used so far, GiB held) readings; None is unreadable."""
        with tempfile.TemporaryDirectory() as tmp:
            cpu, mem = Path(tmp, "cpuacct/cpuacct.usage"), Path(tmp, "memory/memory.usage_in_bytes")
            cpu.parent.mkdir()
            mem.parent.mkdir()
            now = 0.0

            def write(reading) -> None:
                nonlocal now
                if reading is None:
                    cpu.unlink(missing_ok=True)
                    return
                now, used, held = reading
                cpu.write_text(f"{int(used * 1e9)}\n")
                mem.write_text(f"{int(held * 1024**3)}\n")

            write(readings[0])
            meter = core.JobMeter(size, earlier, cgroup=tmp, clock=lambda: now)
            got = None
            for reading in readings[1:]:
                write(reading)
                got = meter.sample()
            return got

    def test_job_meter_counts_the_higher_of_request_and_use(self) -> None:
        # A medium job reserves 0.5 cores and 1 GiB, and may use 4 cores and 8 GiB.
        idle = self._metered("medium", [(0, 5.0, 0.1), (10, 5.1, 0.1)])
        self.assertEqual(idle, {"sec": 10.0, "cpuSec": 5.0, "memGiBSec": 10.0})
        busy = self._metered("medium", [(0, 5.0, 3.0), (10, 17.0, 2.0)])
        self.assertEqual(busy, {"sec": 10.0, "cpuSec": 12.0 * core.CPU_USE_FACTOR, "memGiBSec": 30.0})
        # Modal holds the container to its limit, so the factor doesn't pass it.
        full = self._metered("medium", [(0, 0.0, 0.1), (10, 40.0, 0.1)])
        self.assertEqual(full, {"sec": 10.0, "cpuSec": 40.0, "memGiBSec": 10.0})
        # Each stretch is billed on its own: an idle one doesn't offset a busy one.
        both = self._metered("medium", [(0, 0.0, 0.1), (10, 40.0, 0.1), (20, 40.0, 0.1)])
        self.assertEqual(both, {"sec": 20.0, "cpuSec": 45.0, "memGiBSec": 20.0})
        # What an attempt before a preemption measured is kept.
        again = self._metered("medium", [(0, 0.0, 0.1), (10, 0.0, 0.1)], earlier=busy)
        self.assertEqual(again, {"sec": 20.0, "cpuSec": 23.0, "memGiBSec": 40.0})

    def test_job_meter_leaves_out_what_it_cannot_read(self) -> None:
        self.assertIsNone(self._metered("medium", [None, None]))
        got = self._metered("medium", [(0, 0.0, 0.1), (10, 0.0, 0.1), None, (30, 9.0, 0.1), (35, 9.0, 0.1)])
        self.assertEqual(got, {"sec": 15.0, "cpuSec": 7.5, "memGiBSec": 15.0})

    def test_metered_function_cost(self) -> None:
        cpu, mem = rates.CPU_CORE_SEC_USD, rates.MEM_GIB_SEC_USD
        idle_sec = core.CONTAINER_BOOT_SEC + core.SCALEDOWN_SEC
        reserved = (0.5 * cpu + 1.0 * mem) * idle_sec  # while it boots and scales down
        meter = {"sec": 100.0, "cpuSec": 80.0, "memGiBSec": 150.0}
        cost = core.estimate_job_cost("medium", 100.0, meter=meter)
        self.assertAlmostEqual(cost["usd"], 80.0 * cpu + 150.0 * mem + reserved, places=6)
        self.assertEqual(cost["cpuSec"], 80.0)
        # Seconds no meter covers cost the most the job could have used in them.
        cost = core.estimate_job_cost("medium", 130.0, meter=meter)
        self.assertAlmostEqual(cost["usd"], (80.0 + 120.0) * cpu + (150.0 + 240.0) * mem + reserved, places=6)
        # A job at its limits throughout costs no more than one that nothing measured.
        full = core.estimate_job_cost("medium", 100.0, meter={"sec": 100.0, "cpuSec": 400.0, "memGiBSec": 800.0})
        self.assertLessEqual(full["usd"], core.estimate_job_cost("medium", 100.0)["usd"])
        # The GPU is reserved whole, and a sandbox isn't measured.
        gpu = core.estimate_job_cost("gpu", 100.0, meter=meter)
        self.assertGreater(gpu["usd"], rates.GPU_SEC_USD * (100.0 + idle_sec))
        self.assertEqual(
            core.estimate_job_cost("medium", 100.0, mode="sandbox", meter=meter),
            core.estimate_job_cost("medium", 100.0, mode="sandbox"),
        )

    def test_a_metered_job_is_budgeted_and_settled_by_its_use(self) -> None:
        t0 = datetime(2026, 12, 24, 15, 0, 0, tzinfo=timezone.utc)
        spec = {"id": "lantern.20261224-150000-a1b2", "repo": "lantern", "ref": "20261224-150000-a1b2",
                "cmd": ["true"], "timeoutSec": 900, "size": "medium", "mode": "function"}
        rec = core.new_job_record(core.validate_spec(spec)[4], t0)
        core.transition_job(rec, "running", now=t0, attempt=1)
        now = t0 + timedelta(seconds=100)
        rec["meter"] = {"sec": 95.0, "cpuSec": 47.5, "memGiBSec": 95.0}
        want = core.estimate_job_cost("medium", 100.0, meter=rec["meter"])
        self.assertLess(want["usd"], core.estimate_job_cost("medium", 100.0)["usd"] / 2)
        state = {"config": dict(core.DEFAULT_CONFIG), "jobs": {rec["id"]: rec}}
        self.assertEqual(core.compute_budget(state, now)["runningUSD"], want["usd"])
        # A cancelled job settles from the last measurement and its limits for the seconds since.
        core.transition_job(rec, "cancelled", now=now, exit_code=130)
        self.assertEqual(rec["cost"], want)

    def test_every_container_has_limits_the_estimate_counts(self) -> None:
        # Modal bills max(request, use), so use can't pass what the cap counts: a container is held
        # to what the estimate counts (#362), or is a Function job, whose use is measured and whose
        # limits are counted where it isn't (#770).
        self.assertEqual(core.pinned(2.0), (2.0, 2.0))
        self.assertEqual(core.sandbox_memory("medium"), (4096, 4096 * core.JOB_MEMORY_LIMIT_FACTOR))
        self.assertEqual(core.job_cpu("medium"), (0.5, 4.0))
        self.assertEqual(core.job_memory("medium"), (1024, 4096 * core.JOB_MEMORY_LIMIT_FACTOR))
        self.assertIsInstance(core.job_memory("small")[1], int)
        src = (MODAL_DIR / "agent_box_runner.py").read_text(encoding="utf-8")
        cpus = re.findall(r"(?:\bcpu=|\"cpu\": )([^,\n]+)", src)
        mems = re.findall(r"(?:\bmemory=|\"memory\": )([^\n]+)", src)
        self.assertEqual((len(cpus), len(mems)), (8, 8), (cpus, mems))
        for cpu in cpus:
            self.assertTrue(cpu.startswith(("core.job_cpu(", "core.pinned(")), cpu)
        for mem in mems:
            self.assertTrue(mem.startswith(("core.job_memory(", "core.sandbox_memory(", "core.memory_limit(")), mem)
        # Only the five Function sizes, which run under a JobMeter, reserve less than they may use.
        self.assertEqual(sum(cpu.startswith("core.job_cpu(") for cpu in cpus), 5, cpus)
        self.assertEqual(sum(mem.startswith("core.job_memory(") for mem in mems), 5, mems)
        # The runner's own containers are deployed at the limits their estimates count.
        self.assertIn("memory=core.memory_limit(core.WEB_MEMORY_MIB, core.WEB_MEMORY_LIMIT_MIB),", src)
        self.assertIn("memory=core.memory_limit(core.SUPERVISOR_MEMORY_MIB, core.SUPERVISOR_MEMORY_LIMIT_MIB),", src)
        self.assertIn("core.function_cost_usd(core.WEB_CPU_CORES, core.WEB_MEMORY_LIMIT_MIB, up_sec)", src)
        self.assertIn("SUPERVISOR_CPU_CORES, SUPERVISOR_MEMORY_LIMIT_MIB,", (MODAL_DIR / "core.py").read_text(encoding="utf-8"))

    def test_runner_overhead_counts_toward_the_cap(self) -> None:
        now = datetime(2026, 11, 27, 16, 10, 0, tzinfo=timezone.utc)
        web_id = core.runner_cost_id("web", "ta-01ABC/xyz")
        self.assertEqual(web_id, "_runner-web-ta-01abc-xyz")
        with tempfile.TemporaryDirectory() as tmp:
            costs_dir = Path(tmp) / "_costs"
            core.write_cost_record(costs_dir, "2026-11", "a.20261127-150000-0001", 3.0)
            core.write_cost_record(costs_dir, "2026-11", web_id, 1.5)
            core.write_cost_record(costs_dir, "2026-10", core.runner_cost_id("web", "old"), 9.0)
            # The Dict may be ahead of the Volume; the higher of the two counts.
            store = {"config": {**core.DEFAULT_CONFIG, "capUSD": 5.0}, core.cost_entry_key("2026-11", web_id): 2.0}
            snap = core.snapshot_dict_state(store, costs_root=costs_dir, now=now)
            budget = core.compute_budget(snap, now=now)
            self.assertEqual(budget["spentUSD"], 5.0)
            ok, status, code, _ = core.check_admission(snap, now=now)
            self.assertEqual((ok, status, code), (False, 402, "budget"))

    def test_state_is_read_by_key_from_what_the_volume_lists(self) -> None:
        now = datetime(2026, 11, 27, 16, 10, 0, tzinfo=timezone.utc)

        class ByKey(dict):
            """A Dict too slow to walk (#648)."""

            def _walk(self, *_):
                raise AssertionError("the Dict was walked")

            __iter__ = items = keys = values = _walk

        def rec(job_id: str, state: str) -> dict:
            return {"id": job_id, "state": state, "size": "medium", "mode": "function", "startedAt": "2026-11-27T16:00:00Z"}

        ended = [f"a.2026112{d}-150000-000{d}" for d in range(7)]
        running, stopped, unrecorded = "b.20261127-155000-0011", "a.20261127-155500-0012", "c.20261127-155900-0013"
        web, new_web = core.runner_cost_id("web", "ta-1"), core.runner_cost_id("web", "ta-2")
        with tempfile.TemporaryDirectory() as tmp:
            costs_dir = Path(tmp) / "_costs"
            for job_id in (*ended, running, stopped, unrecorded):
                (Path(tmp) / job_id).mkdir()
            for job_id in ended:
                core.write_cost_record(costs_dir, "2026-11", job_id, 1.0)
            core.write_cost_record(costs_dir, "2026-11", web, 0.5)
            entries = {
                "config": {**core.DEFAULT_CONFIG, "capUSD": 20.0},
                "paused": True,
                **{core.job_entry_key(j): rec(j, "done") for j in ended},
                core.job_entry_key(running): rec(running, "running"),
                core.job_entry_key(stopped): rec(stopped, "running"),
                core.cancelled_entry_key(stopped): True,
                core.cost_entry_key("2026-11", stopped): 0.25,  # its Volume write failed
                core.cost_entry_key("2026-11", web): 0.75,  # ahead of the Volume
                core.cost_entry_key("2026-11", new_web): 0.1,  # not on the Volume yet
            }
            walked = core.snapshot_dict_state(entries, costs_root=costs_dir, now=now)
            volume = core.read_volume_state(tmp, costs_dir, now=now)
            state = core.read_state(ByKey(entries), volume, cost_ids=[new_web])
            newest = core.read_state(ByKey(entries), volume, newest=4, cost_ids=[new_web])

        self.assertEqual(volume["jobs"][:4], [unrecorded, stopped, running, ended[6]])
        # Same answers as a walk, without the records of jobs that ended.
        self.assertEqual(core.build_probe_response(state, now), core.build_probe_response(walked, now))
        self.assertEqual(core.compute_budget(state, now)["spentUSD"], 8.1)
        self.assertEqual(set(state["jobs"]), {running, stopped})
        self.assertEqual(state["jobs"][stopped]["state"], "cancelled")
        self.assertEqual(set(newest["jobs"]), {running, stopped, ended[6]})

    def test_volume_monthly_cost_ledger_and_kept_sandbox_spend(self) -> None:
        now = datetime(2026, 11, 27, 16, 10, 0, tzinfo=timezone.utc)
        with tempfile.TemporaryDirectory() as tmp:
            costs_dir = Path(tmp) / "_costs"
            core.write_cost_record(costs_dir, "2026-11", "a.20261127-150000-0001", 1.25)
            core.write_cost_record(costs_dir, "2026-11", "b.20261127-151000-0002", 0.50)
            # Even if Dict lost all cost:* keys after 7 idle days, Volume ledger recovers them.
            store = {
                "config": dict(core.DEFAULT_CONFIG),
                "job:sb.20261127-160000-0003": {
                    "id": "sb.20261127-160000-0003",
                    "state": "done",
                    "mode": "sandbox",
                    "size": "medium",
                    "startedAt": "2026-11-27T16:00:00Z",
                    "endedAt": "2026-11-27T16:01:00Z",
                    "keepUntil": "2026-11-27T16:15:00Z",
                },
            }
            snap = core.snapshot_dict_state(store, costs_root=costs_dir, now=now)
            budget = core.compute_budget(snap, now=now)
            self.assertEqual(budget["spentUSD"], 1.75)
            # Kept sandbox has been alive 600s since startedAt and isn't settled yet, so runningUSD reflects it.
            expected_kept = core.estimate_job_cost("medium", 600.0, mode="sandbox")["usd"]
            self.assertEqual(budget["runningUSD"], expected_kept)


class ValidationAndLifecycleTest(unittest.TestCase):
    def _spec(self, **overrides) -> dict:
        base = _load_fixture("job-spec.json")
        base.update(overrides)
        return base

    def test_valid_job_id(self) -> None:
        self.assertTrue(core.valid_job_id("lantern.20261127-150405-a1b2"))
        self.assertTrue(core.valid_job_id("a.20261127-000000-0"))
        self.assertFalse(core.valid_job_id("Lantern.20261127-150405-a1b2"))
        self.assertFalse(core.valid_job_id("lantern_1.20261127-150405-a1b2"))
        self.assertFalse(core.valid_job_id("lantern.20261127-150405-xyz"))
        self.assertFalse(core.valid_job_id("h1-pc~lantern.20261127-150405-a1b2"))

    def test_report_cmd_reaches_the_job_and_its_report_only_the_single_job(self) -> None:
        ok, _, _, _, norm = core.validate_spec(self._spec(reportCmd="echo hi"), core.DEFAULT_CONFIG)
        self.assertTrue(ok)
        rec = core.new_job_record(norm)
        self.assertEqual(rec["reportCmd"], "echo hi")
        rec["report"] = "hi\n"
        state = {"config": {}, "jobs": {}}
        self.assertEqual(core.build_job_response(rec, state, with_report=True)["report"], "hi\n")
        self.assertNotIn("report", core.build_job_response(rec, state))

        ok, status, code, _, _ = core.validate_spec(self._spec(reportCmd=["echo"]), core.DEFAULT_CONFIG)
        self.assertEqual((ok, status, code), (False, 400, "invalid"))

    def test_validate_spec_bounds_overrides_and_sandbox_24h_cap(self) -> None:
        ok, _, _, _, norm = core.validate_spec(self._spec(timeoutSec=0), core.DEFAULT_CONFIG)
        self.assertTrue(ok)
        self.assertEqual(norm["timeoutSec"], 3600)
        self.assertEqual(norm["mode"], "function")

        ok, _, _, _, norm = core.validate_spec(self._spec(mode="sandbox"), core.DEFAULT_CONFIG)
        self.assertTrue(ok)
        self.assertEqual(norm["mode"], "sandbox")

        ok, status, err, _, _ = core.validate_spec(self._spec(timeoutSec=3601), core.DEFAULT_CONFIG)
        self.assertFalse(ok)
        self.assertEqual((status, err), (400, "timeout_cap"))

        # Modal 24h (86400s) sandbox lifetime ceiling: timeoutSec + keepSec > 86400 must fail.
        sb_cfg = {**core.DEFAULT_CONFIG, "maxTimeoutSec": 86400, "keepSec": 900, "mode": "sandbox"}
        ok, status, err, _, _ = core.validate_spec(self._spec(timeoutSec=86000, mode="sandbox"), sb_cfg)
        self.assertFalse(ok)
        self.assertEqual((status, err), (400, "timeout_cap"))

        for bad in (
            self._spec(timeoutSec=-1),
            self._spec(timeoutSec=True),
            self._spec(size="xlarge"),
            self._spec(cmd=[]),
            self._spec(cmd=[""]),
            self._spec(repo="other"),
            self._spec(mode="vm"),
            self._spec(env={"K": 123}),
        ):
            ok, status, err, _, _ = core.validate_spec(bad, core.DEFAULT_CONFIG)
            self.assertFalse(ok)
            self.assertEqual((status, err), (400, "invalid"))

    def test_clean_env_and_privilege_drop_kwargs(self) -> None:
        host_env = {
            "PATH": "/usr/local/bin:/usr/bin",
            "HOME": "/root",
            "LANG": "C.UTF-8",
            "MODAL_TOKEN_ID": "ak-secret",
            "MODAL_TOKEN_SECRET": "as-secret",
            "MODAL_IDENTITY_TOKEN": "oidc-jwt",
            "AWS_SECRET_ACCESS_KEY": "nope",
        }
        cleaned = core.build_clean_env(host_env, {"CGO_ENABLED": "1"})
        self.assertEqual(cleaned["PATH"], "/usr/local/bin:/usr/bin")
        self.assertEqual(cleaned["CGO_ENABLED"], "1")
        for secret_key in ("MODAL_TOKEN_ID", "MODAL_TOKEN_SECRET", "MODAL_IDENTITY_TOKEN", "AWS_SECRET_ACCESS_KEY"):
            self.assertNotIn(secret_key, cleaned)

        self.assertEqual(
            core.build_subprocess_kwargs(0),
            {"start_new_session": True, "user": "agent", "group": "agent"},
        )
        self.assertEqual(
            core.build_subprocess_kwargs(1000),
            {"start_new_session": True},
        )

    def test_restrict_jobs_mount_fails_closed(self) -> None:
        def restrict(euid: int = 0, st_uid: int = 0, chmod_error: Exception | None = None) -> None:
            with (
                mock.patch("os.geteuid", lambda: euid, create=True),
                mock.patch("os.chmod", side_effect=chmod_error),
                mock.patch("os.stat", lambda _p: types.SimpleNamespace(st_uid=st_uid, st_mode=0o40700)),
            ):
                core.restrict_jobs_mount("/jobs")

        # Non-root worker must fail closed.
        with self.assertRaises(PermissionError):
            restrict(euid=1000)
        # chmod failure must propagate rather than silently succeeding.
        with self.assertRaises(PermissionError):
            restrict(chmod_error=PermissionError("chmod denied"))
        # Bad ownership must fail closed.
        with self.assertRaises(PermissionError):
            restrict(st_uid=1000)
        restrict()

    def test_upload_bundle_to_sandbox_drains_per_chunk_without_buffer_overflow(self) -> None:
        class _BoundedStdin:
            def __init__(self, cap: int) -> None:
                self.cap = cap
                self.pending = bytearray()
                self.received = bytearray()
                self.eof = False

            def write(self, data: bytes) -> None:
                self.pending.extend(data)
                if len(self.pending) > self.cap:
                    raise BufferError(f"stdin buffer exceeded {self.cap} bytes")

            def drain(self) -> None:
                self.received.extend(self.pending)
                self.pending.clear()

            def write_eof(self) -> None:
                self.eof = True

        class _FakeProc:
            def __init__(self, cap: int) -> None:
                self.stdin = _BoundedStdin(cap)

            def wait(self) -> int:
                return 0 if self.stdin.eof and not self.stdin.pending else 1

        class _FakeSandbox:
            def __init__(self, cap: int) -> None:
                self.proc = _FakeProc(cap)

            def exec(self, *args):
                del args
                return self.proc

        payload = b"x" * (3 * 1024 * 1024)  # 3 MiB > 2 MiB Modal stdin buffer limit
        sb = _FakeSandbox(cap=512 * 1024)
        core.upload_bundle_to_sandbox(sb, payload)
        self.assertEqual(bytes(sb.proc.stdin.received), payload)

    def test_cancellation_tombstone_overrides_racing_worker_write(self) -> None:
        now = datetime(2026, 11, 27, 16, 0, 0, tzinfo=timezone.utc)
        store = {
            "config": dict(core.DEFAULT_CONFIG),
            core.cancelled_entry_key("a.20261127-150000-0001"): True,
            core.job_entry_key("a.20261127-150000-0001"): {
                "id": "a.20261127-150000-0001",
                "state": "done",
                "exit": 0,
                "mode": "function",
                "startedAt": "2026-11-27T15:00:00Z",
                "endedAt": "2026-11-27T15:01:00Z",
            },
        }
        snap = core.snapshot_dict_state(store, now=now)
        rec = snap["jobs"]["a.20261127-150000-0001"]
        self.assertEqual(rec["state"], "cancelled")
        self.assertEqual(rec["exit"], 137)

    def test_admission_includes_running_job_accrued_spend(self) -> None:
        now = datetime(2026, 11, 27, 16, 0, 0, tzinfo=timezone.utc)
        started = now - timedelta(seconds=1000)
        state = {
            "paused": False,
            "config": {**core.DEFAULT_CONFIG, "capUSD": 1.0},
            "costs": {"cost:2026-11:old": 0.90},
            "jobs": {
                "gpu.20261127-150000-0001": {
                    "id": "gpu.20261127-150000-0001",
                    "state": "running",
                    "size": "gpu",
                    "mode": "function",
                    "startedAt": core.format_rfc3339(started),
                }
            },
        }
        ok, status, code, _ = core.check_admission(state, now)
        self.assertFalse(ok)
        self.assertEqual((status, code), (402, "budget"))

    def test_state_transitions_and_preemption_guard(self) -> None:
        rec = core.new_job_record(
            {
                "id": "lantern.20261127-150405-a1b2",
                "repo": "lantern",
                "ref": "20261127-150405-a1b2",
                "cmd": ["echo", "hi"],
                "timeoutSec": 60,
                "size": "small",
                "mode": "sandbox",
            },
            now=datetime(2026, 11, 27, 15, 0, 0, tzinfo=timezone.utc),
        )
        core.transition_job(rec, "running", now=datetime(2026, 11, 27, 15, 0, 2, tzinfo=timezone.utc), attempt=1)
        self.assertEqual(rec["attempt"], 1)
        with self.assertRaises(ValueError):
            core.transition_job(rec, "queued")

        core.transition_job(
            rec,
            "done",
            now=datetime(2026, 11, 27, 15, 0, 12, tzinfo=timezone.utc),
            exit_code=0,
            log_bytes=3,
            tail="hi\n",
            keep_sec=900,
        )
        self.assertEqual(rec["state"], "done")
        self.assertEqual(rec["exit"], 0)
        self.assertEqual(rec["keepUntil"], "2026-11-27T15:15:12Z")
        with self.assertRaises(ValueError):
            core.transition_job(rec, "running")


class LogChunkAndPathSanitizationTest(unittest.TestCase):
    def test_log_chunk_paging_and_invalid_utf8(self) -> None:
        raw = b"a\xffb\xe2\x82\xac"
        c1 = core.build_log_chunk(raw[:3], offset=0, limit=3, stopped=True, total_bytes=len(raw))
        self.assertEqual(c1["offset"], 3)
        self.assertEqual(c1["data"], "a\ufffdb")
        self.assertEqual(c1["dataBase64"], base64.b64encode(b"a\xffb").decode("ascii"))
        self.assertFalse(c1["eof"])
        self.assertTrue(c1["stopped"])
        self.assertEqual(c1["logBytes"], len(raw))

        c2 = core.build_log_chunk(raw[3:], offset=3, limit=10, stopped=True, total_bytes=len(raw))
        self.assertEqual(c2["offset"], len(raw))
        self.assertEqual(c2["data"], "€")
        self.assertNotIn("dataBase64", c2)
        self.assertTrue(c2["eof"])

    def test_log_file_reads_match_whole_file_reads(self) -> None:
        # A multi-byte character straddles the tail's cut in some of these sizes.
        line = "ok €\n".encode("utf-8")
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "job.log"
            self.assertEqual(core.read_log_tail(path), (0, ""))
            self.assertEqual(core.read_log_slice(path, 0, 10), (b"", 0))
            for n in (0, 1, 2, core.TAIL_BYTES // len(line), core.TAIL_BYTES // len(line) + 1, 5000):
                raw = (line * (n + 1))[: n * len(line) + n % 4]
                path.write_bytes(raw)
                self.assertEqual(core.read_log_tail(path), (len(raw), core.compute_tail(raw)), n)
                for offset in (0, 1, 3, len(raw) // 2, len(raw), len(raw) + 7):
                    for limit in (1, 3, 100, core.MAX_LOG_CHUNK):
                        got = core.read_log_slice(path, offset, limit)
                        self.assertEqual(got, (raw[offset : offset + limit], len(raw)), (n, offset, limit))

    def test_sanitize_rel_path_blocks_traversal_and_handles_dashes(self) -> None:
        self.assertEqual(core.sanitize_rel_path("./out/report.xml"), "out/report.xml")
        self.assertEqual(core.sanitize_rel_path("."), ".")
        self.assertEqual(core.sanitize_rel_path("-rf"), "-rf")
        self.assertEqual(core.sanitize_rel_path("--checkpoint=1"), "--checkpoint=1")

        for bad in ("", "/etc/passwd", "../secret", "a/../../b", "C:\\x", "a\\b", "a\x00b"):
            with self.assertRaises(ValueError):
                core.sanitize_rel_path(bad)

    @unittest.skipIf(os.name == "nt", "runs the sandbox's bash script")
    def test_sandbox_tar_script_names_entries_by_base_name(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve() / "lantern"
            nested = root / "nested"
            nested.mkdir(parents=True)
            (nested / "out.txt").write_text("hello\n", encoding="utf-8")
            (nested / "-rf").write_text("dash", encoding="utf-8")
            os.mkfifo(nested / "pipe")  # one of these once failed the pull of its whole folder
            os.link(nested / "-rf", nested / "twin")
            os.symlink("/etc", root / "escape")
            for rel, want in (
                ("nested/out.txt", ["out.txt"]),
                ("nested/-rf", ["-rf"]),
                ("nested", ["nested", "nested/-rf", "nested/out.txt", "nested/pipe", "nested/twin"]),
                ("nested/missing", 3),
                ("escape", 2),
                ("escape/passwd", 2),
                ("..", 2),
            ):
                res = subprocess.run(
                    ["bash", "-c", core.SANDBOX_TAR_SCRIPT, "pull", str(root), rel], capture_output=True, timeout=10
                )
                if isinstance(want, int):
                    self.assertEqual((res.returncode, res.stdout), (want, b""), rel)
                    continue
                self.assertEqual(res.returncode, 0, res.stderr)
                with tarfile.open(fileobj=io.BytesIO(base64.b64decode(res.stdout))) as tf:
                    self.assertEqual(sorted(tf.getnames()), want)
                    self.assertFalse([m.name for m in tf if m.islnk()])

            # tar exits 1 when a file changed as it was read, and the archive is good; 2 is a failure.
            fake = Path(tmp) / "bin" / "tar"
            fake.parent.mkdir()
            for tar_exit, want in ((1, 0), (2, 1)):
                fake.write_text(f'#!/bin/sh\n{shutil.which("tar")} "$@"\nexit {tar_exit}\n', encoding="utf-8")
                fake.chmod(0o755)
                res = subprocess.run(
                    ["bash", "-c", core.SANDBOX_TAR_SCRIPT, "pull", str(root), "nested/out.txt"],
                    capture_output=True,
                    timeout=10,
                    env={**os.environ, "PATH": f"{fake.parent}:{os.environ['PATH']}"},
                )
                self.assertEqual(res.returncode, want, res.stderr)
                with tarfile.open(fileobj=io.BytesIO(base64.b64decode(res.stdout))) as tf:
                    self.assertEqual(tf.extractfile("out.txt").read(), b"hello\n")


class ConfigUpdateTest(unittest.TestCase):
    def test_a_correction_counts_toward_the_cap_in_its_month_only(self) -> None:
        now = datetime(2026, 11, 27, 15, 0, 0, tzinfo=timezone.utc)
        costs = {core.cost_entry_key(m, "a"): 3.0 for m in ("2026-11", "2026-12")}
        for usd, spent, ok in ((22.0, 25.0, False), (21.0, 24.0, True), (-9.0, 0.0, True)):
            _, _, _, _, cfg = core.validate_config_update({}, {"spentAdjust": {"month": "2026-11", "usd": usd}})
            state = {"config": cfg, "costs": costs}
            self.assertEqual(core.compute_budget(state, now)["spentUSD"], spent)
            self.assertEqual(core.check_admission(state, now)[0], ok)
            self.assertEqual(core.build_probe_response(state, now)["spentAdjust"], {"month": "2026-11", "usd": usd})
            self.assertEqual(core.compute_budget(state, now.replace(month=12))["spentUSD"], 3.0)

    def test_a_correction_below_settled_spend_comes_off_running_jobs(self) -> None:
        now = datetime(2026, 11, 27, 15, 0, 0, tzinfo=timezone.utc)
        job = {"id": "b", "state": "running", "startedAt": "2026-11-27T05:00:00Z"}
        state = {"config": {}, "costs": {core.cost_entry_key("2026-11", "a"): 0.1}, "jobs": {"b": job}}
        running = core.compute_budget(state, now)["runningUSD"]
        self.assertGreater(running, 0.2)
        for total in (0.2, 0.0):
            state["config"] = {"spentAdjust": {"month": "2026-11", "usd": total - 0.1 - running}}
            b = core.compute_budget(state, now)
            self.assertEqual(b["spentUSD"], 0)
            self.assertAlmostEqual(b["runningUSD"], total, places=5)

    def test_config_validation_and_sandbox_24h_cap(self) -> None:
        ok, _, _, _, merged = core.validate_config_update(
            core.DEFAULT_CONFIG,
            {"capUSD": 50, "keepSec": 300, "mode": "sandbox"},
        )
        self.assertTrue(ok)
        self.assertEqual(merged["capUSD"], 50.0)
        self.assertEqual(merged["keepSec"], 300)
        self.assertEqual(merged["mode"], "sandbox")

        ok, status, code, _, _ = core.validate_config_update(
            core.DEFAULT_CONFIG,
            {"maxTimeoutSec": 86400, "keepSec": 900, "mode": "sandbox"},
        )
        self.assertFalse(ok)
        self.assertEqual((status, code), (400, "timeout_cap"))

        for bad in (
            "not-a-dict",
            {"unknown": 1},
            {"maxConcurrent": 0},
            {"maxConcurrent": True},
            {"maxTimeoutSec": 0},
            {"keepSec": -1},
            {"spentAdjust": 5},
            {"spentAdjust": {"month": "December", "usd": 5}},
            {"spentAdjust": {"month": "2026-11"}},
            {"mode": "ec2"},
            {"capUSD": -5},
        ):
            ok, status, code, _, _ = core.validate_config_update(core.DEFAULT_CONFIG, bad)
            self.assertFalse(ok)
            self.assertEqual((status, code), (400, "invalid"))


if __name__ == "__main__":
    unittest.main()
