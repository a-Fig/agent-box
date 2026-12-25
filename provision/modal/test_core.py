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
import subprocess
import sys
import tarfile
import tempfile
import types
import unittest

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
        self.assertEqual(rates.RATES_UPDATED, "2026-11-27")
        self.assertEqual(rates.SANDBOX_CPU_MEM_MULTIPLIER, 3.0)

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

        # Also verify app_factory exists and route handler annotations are resolvable.
        fn_map = {n.name: n for n in tree.body if isinstance(n, ast.FunctionDef)}
        self.assertIn("app_factory", fn_map)
        app_fn = fn_map["app_factory"]
        route_handlers = [
            n
            for n in app_fn.body
            if isinstance(n, (ast.FunctionDef, ast.AsyncFunctionDef)) and n.decorator_list
        ]
        self.assertGreaterEqual(len(route_handlers), 10)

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
            self._a_busy_volume_hides_no_jobs_or_spend(runner)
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
        self.assertEqual(core.check_admission(state, {})[1:3], (402, "budget"))


class GoldenFixturesTest(unittest.TestCase):
    def test_all_fixtures_discovered(self) -> None:
        names = sorted(p.name for p in FIXTURES_DIR.glob("*.json"))
        self.assertEqual(
            names,
            [
                "cancel.json",
                "config.json",
                "error-budget.json",
                "error-busy.json",
                "error-gone.json",
                "error-paused.json",
                "job-done.json",
                "job-list.json",
                "job-queued.json",
                "job-spec.json",
                "log-chunk.json",
                "pause.json",
                "probe.json",
                "stop.json",
            ],
        )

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
        store: dict = {}
        status, body = core.submit_job(store, spec_fx)
        self.assertEqual(status, 201)
        self.assertEqual(body, queued_fx)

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
        full_log = b"x" * prefix_len + tail_bytes
        got = core.build_log_chunk(full_log, offset=prefix_len, limit=core.MAX_LOG_CHUNK, paused=False, stopped=True)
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
        gone_fx = _load_fixture("error-gone.json")

        spec = _load_fixture("job-spec.json")
        now = datetime(2026, 11, 27, 15, 0, 0, tzinfo=timezone.utc)

        ok, status, code, msg = core.check_admission({"paused": True, "config": core.DEFAULT_CONFIG}, spec, now)
        self.assertFalse(ok)
        self.assertEqual(status, 423)
        self.assertEqual(core.error_envelope(code, msg), paused_fx)

        ok, status, code, msg = core.check_admission(
            {"paused": False, "config": core.DEFAULT_CONFIG, "spentUSD": 25.0, "runningUSD": 0.0},
            spec,
            now,
        )
        self.assertFalse(ok)
        self.assertEqual(status, 402)
        self.assertEqual(core.error_envelope(code, msg), budget_fx)

        ok, status, code, msg = core.check_admission(
            {"paused": False, "config": core.DEFAULT_CONFIG, "spentUSD": 0.0, "runningUSD": 0.0, "running": 4},
            spec,
            now,
        )
        self.assertFalse(ok)
        self.assertEqual(status, 409)
        self.assertEqual(core.error_envelope(code, msg), busy_fx)

        self.assertEqual(
            core.error_envelope("gone", "Sandbox is no longer kept; files are unavailable."),
            gone_fx,
        )

    def test_control_response_shapes(self) -> None:
        cancel_fx = _load_fixture("cancel.json")
        pause_fx = _load_fixture("pause.json")
        stop_fx = _load_fixture("stop.json")
        self.assertEqual(set(cancel_fx.keys()), {"cancelled", "exit"})
        self.assertEqual(set(pause_fx.keys()), {"paused"})
        self.assertEqual(set(stop_fx.keys()), {"stopped"})


class SizingAndCostTest(unittest.TestCase):
    def test_size_table_mirrors_go_sizes(self) -> None:
        self.assertEqual(core.SIZES["mini"].vcpus, 1)
        self.assertEqual(core.SIZES["mini"].cpu_cores, 0.5)
        self.assertEqual(core.SIZES["mini"].mem_gib, 1)
        self.assertEqual(core.SIZES["small"].vcpus, 2)
        self.assertEqual(core.SIZES["small"].cpu_cores, 1.0)
        self.assertEqual(core.SIZES["small"].mem_gib, 2)
        self.assertEqual(core.SIZES["medium"].vcpus, 4)
        self.assertEqual(core.SIZES["medium"].cpu_cores, 2.0)
        self.assertEqual(core.SIZES["medium"].mem_gib, 4)
        self.assertEqual(core.SIZES["large"].vcpus, 8)
        self.assertEqual(core.SIZES["large"].cpu_cores, 4.0)
        self.assertEqual(core.SIZES["large"].mem_gib, 8)
        self.assertEqual(core.SIZES["gpu"].vcpus, 6)
        self.assertEqual(core.SIZES["gpu"].cpu_cores, 3.0)
        self.assertEqual(core.SIZES["gpu"].mem_gib, 8)
        self.assertTrue(core.SIZES["gpu"].gpu)

    def test_function_and_sandbox_cost_math(self) -> None:
        fn_cost = core.estimate_job_cost("medium", 100.0, mode="function")
        # A Function's container is billed from its boot to the end of its scaledown window (#362).
        fn_sec = 100.0 + core.CONTAINER_BOOT_SEC + core.SCALEDOWN_SEC
        # Memory is counted at its limit, JOB_MEMORY_LIMIT_FACTOR times the size's.
        mem_gib = 4 * core.JOB_MEMORY_LIMIT_FACTOR
        expected_fn = round(2.0 * fn_sec * rates.CPU_CORE_SEC_USD + mem_gib * fn_sec * rates.MEM_GIB_SEC_USD, 6)
        self.assertEqual(fn_cost["usd"], expected_fn)
        self.assertEqual(fn_cost["cpuSec"], 200.0)
        self.assertEqual(fn_cost["gpuSec"], 0)

        sb_cost = core.estimate_job_cost("medium", 100.0, mode="sandbox")
        # A sandbox is billed from its boot and terminated at the end, and the job also bills its
        # supervisor Function, from a minute before the job to its scaledown (#362).
        sb_sec = 100.0 + core.CONTAINER_BOOT_SEC
        supervisor = core.function_cost_usd(core.SUPERVISOR_CPU_CORES, core.SUPERVISOR_MEMORY_LIMIT_MIB, 220.0)
        self.assertGreater(supervisor, 0)
        expected_sb = (2.0 * rates.CPU_CORE_SEC_USD + mem_gib * rates.MEM_GIB_SEC_USD) * sb_sec * 3.0 + supervisor
        self.assertAlmostEqual(sb_cost["usd"], round(expected_sb, 6), places=6)
        self.assertEqual(sb_cost["cpuSec"], 200.0)
        self.assertEqual(sb_cost["gpuSec"], 0)

    def test_gpu_rates_1x_in_both_modes(self) -> None:
        for gpu_type, gpu_rate in rates.GPU_RATES_USD_PER_SEC.items():
            fn = core.estimate_job_cost("gpu", 60.0, mode="function", gpu_type=gpu_type)
            sb = core.estimate_job_cost("gpu", 60.0, mode="sandbox", gpu_type=gpu_type)
            per_sec = 3.0 * rates.CPU_CORE_SEC_USD + 8 * core.JOB_MEMORY_LIMIT_FACTOR * rates.MEM_GIB_SEC_USD
            fn_sec = 60.0 + core.CONTAINER_BOOT_SEC + core.SCALEDOWN_SEC
            sb_sec = 60.0 + core.CONTAINER_BOOT_SEC
            self.assertAlmostEqual(fn["usd"], per_sec * fn_sec + gpu_rate * fn_sec, places=5)
            supervisor = core.function_cost_usd(core.SUPERVISOR_CPU_CORES, core.SUPERVISOR_MEMORY_LIMIT_MIB, 180.0)
            self.assertAlmostEqual(sb["usd"], per_sec * sb_sec * 3.0 + gpu_rate * sb_sec + supervisor, places=5)
            self.assertEqual(fn["gpuSec"], 60.0)
            self.assertEqual(sb["gpuSec"], 60.0)

    def test_runner_container_cost_by_month(self) -> None:
        rate = core.WEB_CPU_CORES * rates.CPU_CORE_SEC_USD + (core.WEB_MEMORY_MIB / 1024) * rates.MEM_GIB_SEC_USD
        start = datetime(2026, 11, 27, 16, 0, 0, tzinfo=timezone.utc)
        # Ten minutes up, counted with its boot and two ticks ahead.
        got = core.container_cost_by_month(start, start + timedelta(minutes=10), core.WEB_CPU_CORES, core.WEB_MEMORY_MIB)
        self.assertEqual(list(got), ["2026-11"])
        self.assertAlmostEqual(got["2026-11"], rate * (600 + 30 + 120), places=6)
        # Across a month (and a year) boundary, each month gets its own part.
        start = datetime(2026, 12, 31, 23, 59, 0, tzinfo=timezone.utc)
        got = core.container_cost_by_month(start, start + timedelta(minutes=2), core.WEB_CPU_CORES, core.WEB_MEMORY_MIB, ahead_sec=0)
        self.assertEqual(sorted(got), ["2026-12", "2027-01"])
        self.assertAlmostEqual(got["2026-12"], rate * 60, places=6)
        self.assertAlmostEqual(got["2027-01"], rate * 60, places=6)
        self.assertEqual(core.container_cost_by_month(start, start, 0.5, 512, ahead_sec=0), {})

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
        # A medium job reserves 0.5 cores and 1 GiB, and may use 2 cores and 8 GiB.
        idle = self._metered("medium", [(0, 5.0, 0.1), (10, 5.1, 0.1)])
        self.assertEqual(idle, {"sec": 10.0, "cpuSec": 5.0, "memGiBSec": 10.0})
        busy = self._metered("medium", [(0, 5.0, 3.0), (10, 17.0, 2.0)])
        self.assertEqual(busy, {"sec": 10.0, "cpuSec": 12.0 * core.CPU_USE_FACTOR, "memGiBSec": 30.0})
        # Modal holds the container to its limit, so the factor doesn't pass it.
        full = self._metered("medium", [(0, 0.0, 0.1), (10, 20.0, 0.1)])
        self.assertEqual(full, {"sec": 10.0, "cpuSec": 20.0, "memGiBSec": 10.0})
        # Each stretch is billed on its own: an idle one doesn't offset a busy one.
        both = self._metered("medium", [(0, 0.0, 0.1), (10, 20.0, 0.1), (20, 20.0, 0.1)])
        self.assertEqual(both, {"sec": 20.0, "cpuSec": 25.0, "memGiBSec": 20.0})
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
        self.assertAlmostEqual(cost["usd"], (80.0 + 60.0) * cpu + (150.0 + 240.0) * mem + reserved, places=6)
        # A job at its limits throughout costs no more than one that nothing measured.
        full = core.estimate_job_cost("medium", 100.0, meter={"sec": 100.0, "cpuSec": 200.0, "memGiBSec": 800.0})
        self.assertLessEqual(full["usd"], core.estimate_job_cost("medium", 100.0)["usd"])
        # The GPU is reserved whole, and a sandbox isn't measured.
        gpu = core.estimate_job_cost("gpu", 100.0, meter=meter)
        self.assertGreater(gpu["usd"], rates.GPU_RATES_USD_PER_SEC[core.DEFAULT_GPU_TYPE] * (100.0 + idle_sec))
        self.assertEqual(
            core.estimate_job_cost("medium", 100.0, mode="sandbox", meter=meter),
            core.estimate_job_cost("medium", 100.0, mode="sandbox"),
        )

    def test_a_metered_job_is_budgeted_and_settled_by_its_use(self) -> None:
        t0 = datetime(2026, 12, 24, 15, 0, 0, tzinfo=timezone.utc)
        store: dict = {}
        spec = {"id": "lantern.20261224-150000-a1b2", "repo": "lantern", "ref": "20261224-150000-a1b2",
                "cmd": ["true"], "timeoutSec": 900, "size": "medium", "mode": "function"}
        core.submit_job(store, spec, now=t0)
        rec = next(v for v in store.values() if isinstance(v, dict) and v.get("id") == spec["id"])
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
        self.assertEqual(core.job_cpu("medium"), (0.5, 2.0))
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
        self.assertIn("core.container_cost_by_month(started, now, core.WEB_CPU_CORES, core.WEB_MEMORY_LIMIT_MIB)", src)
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
            ok, status, code, _ = core.check_admission(snap, {}, now=now)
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
            core.write_cost_record(costs_dir, "2026-11", "a.20261127-150000-0001", 1.25, settled_at="2026-11-27T15:05:00Z")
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

        # Function GPU normalizes gpuType to deployed worker GPU type.
        ok, _, _, _, norm = core.validate_spec(
            self._spec(size="gpu", gpuType="H100"),
            core.DEFAULT_CONFIG,
            deployed_gpu_type="T4",
        )
        self.assertTrue(ok)
        self.assertEqual(norm["gpuType"], "T4")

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
            self._spec(source={"commit": "bad", "dirty": False, "snapshotCommit": "a" * 40}),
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
        # Non-root worker must fail closed.
        with self.assertRaises(PermissionError):
            core.restrict_jobs_mount("/jobs", euid=1000)

        # chmod failure must propagate rather than silently succeeding.
        def _boom_chmod(_p, _mode):
            raise PermissionError("chmod denied")

        with self.assertRaises(PermissionError):
            core.restrict_jobs_mount("/jobs", euid=0, chmod_fn=_boom_chmod)

        # Bad ownership or loose mode must fail closed.
        fake_stat_bad = type("St", (), {"st_uid": 1000, "st_mode": 0o40700})()
        with self.assertRaises(PermissionError):
            core.restrict_jobs_mount(
                "/jobs", euid=0, chmod_fn=lambda _p, _m: None, stat_fn=lambda _p: fake_stat_bad
            )

        fake_stat_ok = type("St", (), {"st_uid": 0, "st_mode": 0o40700})()
        core.restrict_jobs_mount(
            "/jobs", euid=0, chmod_fn=lambda _p, _m: None, stat_fn=lambda _p: fake_stat_ok
        )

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
                    "gpuType": "T4",
                    "startedAt": core.format_rfc3339(started),
                }
            },
        }
        ok, status, code, _ = core.check_admission(state, self._spec(), now)
        self.assertFalse(ok)
        self.assertEqual((status, code), (402, "budget"))

    def test_idempotent_duplicate_submit_survives_config_changes(self) -> None:
        store: dict = {}
        spec = self._spec(timeoutSec=900)
        t0 = datetime(2026, 11, 27, 15, 0, 0, tzinfo=timezone.utc)
        status1, body1 = core.submit_job(store, spec, now=t0)
        self.assertEqual(status1, 201)
        self.assertEqual(body1, {"id": spec["id"], "state": "queued"})

        # Lower maxTimeoutSec below 900 and pause the runner: duplicate id must still return 200.
        store["config"] = {**core.DEFAULT_CONFIG, "maxTimeoutSec": 60}
        store["paused"] = True
        status2, body2 = core.submit_job(store, spec, now=t0 + timedelta(seconds=5))
        self.assertEqual(status2, 200)
        self.assertEqual(body2["id"], spec["id"])
        self.assertEqual(body2["state"], "queued")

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
    def test_parse_int_query(self) -> None:
        self.assertEqual(core.parse_int_query(None, "limit", 20, min_value=1, max_value=200), 20)
        self.assertEqual(core.parse_int_query("500", "limit", 20, min_value=1, max_value=200), 200)
        self.assertEqual(core.parse_int_query("0", "offset", 0, min_value=0), 0)
        # Empty query values (?offset=, ?limit=, ?wait=) must reject with ValueError (400 invalid).
        for param_name, min_val in (("offset", 0), ("limit", 1), ("wait", 0)):
            with self.assertRaises(ValueError):
                core.parse_int_query("", param_name, 0, min_value=min_val)
        for bad in ("abc", "1.5", "-1", "1_0", " 1"):
            with self.assertRaises(ValueError):
                core.parse_int_query(bad, "offset", 0, min_value=0)

    def test_log_chunk_paging_and_invalid_utf8(self) -> None:
        raw = b"a\xffb\xe2\x82\xac"
        c1 = core.build_log_chunk(raw, offset=0, limit=3, stopped=True)
        self.assertEqual(c1["offset"], 3)
        self.assertEqual(c1["data"], "a\ufffdb")
        self.assertEqual(c1["dataBase64"], base64.b64encode(b"a\xffb").decode("ascii"))
        self.assertFalse(c1["eof"])
        self.assertTrue(c1["stopped"])
        self.assertEqual(c1["logBytes"], len(raw))

        c2 = core.build_log_chunk(raw, offset=3, limit=10, stopped=True)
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
                        data, total = core.read_log_slice(path, offset, limit)
                        self.assertEqual(
                            core.build_log_chunk(data, offset=offset, limit=limit, stopped=True, total_bytes=total),
                            core.build_log_chunk(raw, offset=offset, limit=limit, stopped=True),
                            (n, offset, limit),
                        )

    def test_sanitize_rel_path_and_safe_tar_blocks_traversal_symlinks_and_handles_dashes(self) -> None:
        self.assertEqual(core.sanitize_rel_path("./out/report.xml"), "out/report.xml")
        self.assertEqual(core.sanitize_rel_path("."), ".")
        self.assertEqual(core.sanitize_rel_path("-rf"), "-rf")
        self.assertEqual(core.sanitize_rel_path("--checkpoint=1"), "--checkpoint=1")

        for bad in ("", "/etc/passwd", "../secret", "a/../../b", "C:\\x", "a\\b", "a\x00b"):
            with self.assertRaises(ValueError):
                core.sanitize_rel_path(bad)

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "work"
            outside = Path(tmp) / "outside.txt"
            root.mkdir()
            outside.write_text("secret", encoding="utf-8")
            (root / "-rf").write_text("dash", encoding="utf-8")
            (root / "--checkpoint=1").write_text("ckpt", encoding="utf-8")

            # Leading-dash filenames archive safely without flag injection.
            for dash_name in ("-rf", "--checkpoint=1"):
                tar_bytes = core.create_safe_tar_bytes(root, dash_name)
                with tarfile.open(fileobj=io.BytesIO(tar_bytes), mode="r:") as tf:
                    self.assertEqual(tf.getnames(), [dash_name])

            link = root / "escape"
            try:
                os.symlink(outside, link)
            except (OSError, NotImplementedError):
                return
            with self.assertRaises(ValueError):
                core.sanitize_rel_path("escape", root=root)
            with self.assertRaises(ValueError):
                core.create_safe_tar_bytes(root, "escape")

    @unittest.skipIf(os.name == "nt", "dir_fd/O_NOFOLLOW requires POSIX")
    def test_actual_sandbox_tar_script_toctou_free(self) -> None:
        """Execute the actual SANDBOX_TAR_SCRIPT used by agent_box_runner against a real tree."""
        with tempfile.TemporaryDirectory() as tmp:
            work_parent = Path(tmp) / "work"
            work_parent.mkdir()
            root = work_parent / "lantern"
            outside = Path(tmp) / "outside.txt"
            outside_dir = Path(tmp) / "outside-dir"
            outside_dir.mkdir()
            (outside_dir / "secret.txt").write_text("secret", encoding="utf-8")
            root.mkdir()
            outside.write_text("secret", encoding="utf-8")
            (root / "nested").mkdir()
            (root / "nested" / "out.txt").write_text("hello\n", encoding="utf-8")
            (root / "-rf").write_text("dash-file", encoding="utf-8")
            os.symlink(outside, root / "escape-link")
            os.symlink(outside, root / "nested" / "inner-escape")
            os.mkfifo(root / "blocking-pipe")

            # Regular nested file succeeds.
            res = subprocess.run(
                [sys.executable, "-c", core.SANDBOX_TAR_SCRIPT, str(work_parent), "lantern", "nested/out.txt"],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            with tarfile.open(fileobj=io.BytesIO(base64.b64decode(res.stdout)), mode="r:") as tf:
                self.assertEqual(tf.getnames(), ["nested/out.txt"])
                self.assertEqual(tf.extractfile("nested/out.txt").read(), b"hello\n")

            # Leading-dash filename archives safely without flag injection.
            res_dash = subprocess.run(
                [sys.executable, "-c", core.SANDBOX_TAR_SCRIPT, str(work_parent), "lantern", "-rf"],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(res_dash.returncode, 0, res_dash.stderr)
            with tarfile.open(fileobj=io.BytesIO(base64.b64decode(res_dash.stdout)), mode="r:") as tf:
                self.assertEqual(tf.getnames(), ["-rf"])

            # Directory walk drops symlink children rather than following them.
            res_dir = subprocess.run(
                [sys.executable, "-c", core.SANDBOX_TAR_SCRIPT, str(work_parent), "lantern", "nested"],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(res_dir.returncode, 0, res_dir.stderr)
            with tarfile.open(fileobj=io.BytesIO(base64.b64decode(res_dir.stdout)), mode="r:") as tf:
                self.assertEqual(tf.getnames(), ["nested", "nested/out.txt"])

            # Direct symlink, traversal, or named FIFO exits with code 2 immediately without blocking.
            for bad_rel in ("escape-link", "nested/inner-escape", "../outside.txt", "blocking-pipe"):
                res_bad = subprocess.run(
                    [sys.executable, "-c", core.SANDBOX_TAR_SCRIPT, str(work_parent), "lantern", bad_rel],
                    capture_output=True,
                    text=True,
                    timeout=5,
                    check=False,
                )
                self.assertEqual(res_bad.returncode, 2, (bad_rel, res_bad.returncode, res_bad.stderr))

            # Symlinked workspace root /work/<repo> must be rejected immediately with code 2.
            os.symlink(outside_dir, work_parent / "evil-repo")
            for rel_arg in (".", "secret.txt"):
                res_root_sym = subprocess.run(
                    [sys.executable, "-c", core.SANDBOX_TAR_SCRIPT, str(work_parent), "evil-repo", rel_arg],
                    capture_output=True,
                    text=True,
                    timeout=5,
                    check=False,
                )
                self.assertEqual(res_root_sym.returncode, 2, (rel_arg, res_root_sym.returncode, res_root_sym.stderr))

            # Missing file exits with code 3 (404 not_found).
            res_missing = subprocess.run(
                [sys.executable, "-c", core.SANDBOX_TAR_SCRIPT, str(work_parent), "lantern", "does-not-exist"],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(res_missing.returncode, 3)


class ConfigUpdateTest(unittest.TestCase):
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
            {"mode": "ec2"},
            {"capUSD": -5},
        ):
            ok, status, code, _, _ = core.validate_config_update(core.DEFAULT_CONFIG, bad)
            self.assertFalse(ok)
            self.assertEqual((status, code), (400, "invalid"))


if __name__ == "__main__":
    unittest.main()
