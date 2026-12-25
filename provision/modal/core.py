"""Pure-stdlib runner-v1 protocol logic, validation, sizing, and cost math.

Zero third-party or `modal` imports so unit tests run anywhere with `python3 -m unittest`.
Matches docs/runner-protocol.md, docs/protocol/runner-v1/*.json, and internal/mode/size.go.
"""

from __future__ import annotations

import base64
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
from datetime import datetime, timezone
import io
import json
import math
import os
from pathlib import Path, PurePosixPath, PureWindowsPath
import re
import sys
import tarfile
import time
from typing import Any, Callable, Iterable, Mapping, MutableMapping

from rates import (
    CPU_CORE_SEC_USD,
    DEFAULT_GPU_TYPE,
    GPU_RATES_USD_PER_SEC,
    MEM_GIB_SEC_USD,
    SANDBOX_CPU_MEM_MULTIPLIER,
)

PROTOCOL_VERSION = 1
TAIL_BYTES = 2048  # dash.TailBytes (2 KiB)
MAX_LOG_CHUNK = 65536  # dash.MaxLogChunk (64 KiB)
# A reportCmd prints what matters most first, and the report travels in the job record.
MAX_REPORT_BYTES = 64 * 1024
MAX_POLL_WAIT_SEC = 25
DEFAULT_LIST_LIMIT = 20
MAX_LIST_LIMIT = 200
READ_THREADS = 32  # reads of the Dict or the Volume at once
MAX_SANDBOX_LIFETIME_SEC = 86400  # Modal Sandbox hard 24h timeout ceiling

MODES = ("function", "sandbox")
ACTIVE_STATES = frozenset({"queued", "running"})
TERMINAL_STATES = frozenset({"done", "cancelled", "lost"})
ALL_STATES = ACTIVE_STATES | TERMINAL_STATES

# Allowlisted host env vars passed into untrusted job subprocesses; never pass MODAL_* tokens.
SAFE_ENV_KEYS = (
    "PATH",
    "HOME",
    "TMPDIR",
    "LANG",
    "LC_ALL",
    "TERM",
    "USER",
    "SHELL",
    "GOPATH",
    "GOCACHE",
    "GOMODCACHE",
    "UV_CACHE_DIR",
)

# Exact regexes matching cmd/box/box.go (validBox, validJob) and internal/dash/types.go.
VALID_BOX_RE = re.compile(r"^[a-z][a-z0-9-]{0,62}$")
VALID_REF_RE = re.compile(r"^[0-9]{8}-[0-9]{6}-[0-9a-f]+$")
VALID_JOB_ID_RE = re.compile(r"^[a-z][a-z0-9-]*\.[0-9]{8}-[0-9]{6}-[0-9a-f]+$")
VALID_HEX_OID_RE = re.compile(r"^(?:[0-9a-fA-F]{40}|[0-9a-fA-F]{64})$")

DEFAULT_CONFIG: dict[str, Any] = {
    "capUSD": 25.0,
    "creditUSD": 30.0,
    "warnAt": 0.75,
    "maxConcurrent": 4,
    "maxTimeoutSec": 3600,
    "keepSec": 0,
    "mode": "function",
    "gpuType": DEFAULT_GPU_TYPE,
}

MUTABLE_CONFIG_KEYS = frozenset(
    {"capUSD", "creditUSD", "warnAt", "maxConcurrent", "maxTimeoutSec", "keepSec", "mode", "gpuType"}
)
CONFIG_RESPONSE_KEYS = ("capUSD", "maxConcurrent", "maxTimeoutSec", "keepSec", "mode")


@dataclass(frozen=True)
class SizeSpec:
    """Resource spec mirroring internal/mode/size.go (CPUs -> Modal physical cores)."""

    name: str
    vcpus: int
    mem_gib: int
    disk_gib: int
    gpu: bool = False

    @property
    def cpu_cores(self) -> float:
        """Modal allocates physical cores where 1 physical core = 2 vCPUs."""
        return self.vcpus / 2.0

    @property
    def memory_mib(self) -> int:
        return self.mem_gib * 1024


# Mirrors internal/mode/size.go CPUs (1, 2, 4, 8, 6 vCPUs -> 0.5, 1.0, 2.0, 4.0, 3.0 physical cores).
SIZES: dict[str, SizeSpec] = {
    "mini": SizeSpec(name="mini", vcpus=1, mem_gib=1, disk_gib=18, gpu=False),
    "small": SizeSpec(name="small", vcpus=2, mem_gib=2, disk_gib=18, gpu=False),
    "medium": SizeSpec(name="medium", vcpus=4, mem_gib=4, disk_gib=30, gpu=False),
    "large": SizeSpec(name="large", vcpus=8, mem_gib=8, disk_gib=40, gpu=False),
    "gpu": SizeSpec(name="gpu", vcpus=6, mem_gib=8, disk_gib=40, gpu=True),
}
SIZE_ORDER = ("mini", "small", "medium", "large", "gpu")

# The runner's own containers, which Modal bills like any Function (#362): the web endpoint, and
# the supervisor each sandbox job runs in. agent_box_runner.py reserves them at these sizes.
# Each is (request, limit) for memory: Modal kills a container at its memory limit, and these
# hold whole bundles and logs, so the limit leaves room, and the estimate counts the limit.
WEB_CPU_CORES = 0.5
WEB_MEMORY_MIB = 512
WEB_MEMORY_LIMIT_MIB = 2048
SUPERVISOR_CPU_CORES = 0.25
SUPERVISOR_MEMORY_MIB = 256
SUPERVISOR_MEMORY_LIMIT_MIB = 1024
# A job may use up to this many times its size's memory before Modal kills it.
JOB_MEMORY_LIMIT_FACTOR = 2
# A Function job reserves this share of its size's CPU and memory and may use up to its limits.
# Modal bills the higher of the two, so what a job leaves idle costs a quarter of what it did;
# JobMeter measures the use for the cap (#770).
JOB_REQUEST_FRACTION = 0.25
# A sandbox's supervisor starts before its job does (spawn, image, Sandbox.create); this much of
# that is counted on top of the job's own run time, erring high.
SUPERVISOR_START_SEC = 60.0
# Modal bills a container from its boot, which comes before a job's startedAt, and a Function's
# container for its scaledown window after its last input (60 s by default). Every container's
# estimate counts both (#362).
CONTAINER_BOOT_SEC = 30.0
SCALEDOWN_SEC = 60.0
# How often the web container bills its uptime. Each write counts its boot and two intervals
# ahead, so the time after its last write, and a slow write, are counted too.
OVERHEAD_TICK_SEC = 60.0
OVERHEAD_AHEAD_SEC = CONTAINER_BOOT_SEC + 2 * OVERHEAD_TICK_SEC


def pinned(cores: float) -> tuple[float, float]:
    """A Modal CPU (request, limit) pair holding a container to the cores it reserves.

    Modal bills CPU and memory at the higher of the request and the use, and a container may
    otherwise burst 16 cores past its request. Nothing measures these containers (a sandbox, and
    the runner's own), so without the limit the cap's estimate could run low (#362).
    """
    return (cores, cores)


def memory_limit(request_mib: int, limit_mib: int) -> tuple[int, int]:
    """A Modal memory (request, limit) pair; the estimate counts the limit (#362)."""
    return (int(request_mib), int(limit_mib))


def sandbox_memory(size: str) -> tuple[int, int]:
    """A sandbox's memory request (its size) and limit (JOB_MEMORY_LIMIT_FACTOR times that)."""
    mib = SIZES[size].memory_mib
    return memory_limit(mib, mib * JOB_MEMORY_LIMIT_FACTOR)


def job_cpu(size: str) -> tuple[float, float]:
    """A Function job's CPU request (JOB_REQUEST_FRACTION of its size) and limit (its size)."""
    cores = SIZES[size].cpu_cores
    return (cores * JOB_REQUEST_FRACTION, cores)


def job_memory(size: str) -> tuple[int, int]:
    """A Function job's memory request (JOB_REQUEST_FRACTION of its size) and limit."""
    mib = SIZES[size].memory_mib
    return memory_limit(int(mib * JOB_REQUEST_FRACTION), mib * JOB_MEMORY_LIMIT_FACTOR)


def utc_now(now: datetime | None = None) -> datetime:
    """Return an aware UTC datetime."""
    if now is None:
        return datetime.now(timezone.utc)
    if now.tzinfo is None:
        return now.replace(tzinfo=timezone.utc)
    return now.astimezone(timezone.utc)


def format_rfc3339(dt: datetime) -> str:
    """Format a datetime as RFC 3339 UTC with Z suffix."""
    return utc_now(dt).strftime("%Y-%m-%dT%H:%M:%SZ")


def parse_rfc3339(value: str | None) -> datetime | None:
    """Parse an RFC 3339 timestamp string into an aware UTC datetime."""
    if not value or not isinstance(value, str):
        return None
    raw = value[:-1] + "+00:00" if value.endswith("Z") else value
    try:
        dt = datetime.fromisoformat(raw)
    except ValueError:
        return None
    return utc_now(dt)


def month_key(now: datetime | None = None) -> str:
    """Return YYYY-MM UTC month key."""
    return utc_now(now).strftime("%Y-%m")


def cost_entry_key(month: str, job_id: str) -> str:
    """Return the Dict key for one job's settled monthly spend."""
    return f"cost:{month}:{job_id}"


def job_entry_key(job_id: str) -> str:
    """Return the Dict key for one job record."""
    return f"job:{job_id}"


def call_entry_key(job_id: str) -> str:
    """Return the Dict key storing a job's Modal FunctionCall ID."""
    return f"call:{job_id}"


def sandbox_entry_key(job_id: str) -> str:
    """Return the Dict key storing a job's Modal Sandbox ID."""
    return f"sandbox:{job_id}"


def cancelled_entry_key(job_id: str) -> str:
    """Return the immutable Dict tombstone key set when a job is cancelled."""
    return f"cancelled:{job_id}"


def build_subprocess_kwargs(
    euid: int,
    user: str = "agent",
    group: str = "agent",
) -> dict[str, Any]:
    """Return subprocess.Popen kwargs that drop privileges when running as root."""
    kwargs: dict[str, Any] = {"start_new_session": True}
    if euid == 0:
        kwargs["user"] = user
        kwargs["group"] = group
    return kwargs


def report_args(report_cmd: str) -> list[str]:
    """The argv that runs a job's reportCmd, ended after 10 seconds so it can't hold the result back."""
    return ["timeout", "-k", "1", "10", "bash", "-c", report_cmd]


def restrict_jobs_mount(
    jobs_mount: str | os.PathLike[str],
    *,
    euid: int | None = None,
    chmod_fn: Any = None,
    stat_fn: Any = None,
) -> None:
    """Fail-closed enforcement that Function workers run as root with 0700 root-owned /jobs."""
    uid = os.geteuid() if euid is None else euid
    if uid != 0:
        raise PermissionError(
            f"Function worker must run as root (euid=0) to isolate {jobs_mount}; got euid={uid}"
        )
    mount_str = os.fspath(jobs_mount)
    do_chmod = os.chmod if chmod_fn is None else chmod_fn
    do_stat = os.stat if stat_fn is None else stat_fn
    do_chmod(mount_str, 0o700)
    st = do_stat(mount_str)
    if st.st_uid != 0 or (st.st_mode & 0o077) != 0:
        raise PermissionError(
            f"{mount_str} must be owned by uid 0 with mode 0700 (got uid={st.st_uid}, mode={oct(st.st_mode & 0o777)})"
        )


def upload_bundle_to_sandbox(sb: Any, bundle_bytes: bytes, chunk_size: int = 262144) -> None:
    """Stream bundle bytes into /tmp/repo.bundle inside a Sandbox, draining every chunk."""
    proc = sb.exec("sh", "-c", "cat > /tmp/repo.bundle")
    for idx in range(0, len(bundle_bytes), chunk_size):
        proc.stdin.write(bundle_bytes[idx : idx + chunk_size])
        if hasattr(proc.stdin, "drain"):
            proc.stdin.drain()
    proc.stdin.write_eof()
    if hasattr(proc.stdin, "drain"):
        proc.stdin.drain()
    rc = proc.wait()
    if rc != 0:
        raise RuntimeError(f"bundle upload into sandbox failed with exit code {rc}")


# Executed via `python3 -c` inside a Sandbox (and directly in unit tests) for TOCTOU-free tar export.
# Args: <work_parent> <repo_name> <rel_path>
# Exit codes: 0=ok (base64 tar on stdout), 2=symlink escape / FIFO / illegal path, 3=not found.
SANDBOX_TAR_SCRIPT = (
    "import base64, errno, io, os, stat, sys, tarfile\n"
    "O_NOFOLLOW = getattr(os, 'O_NOFOLLOW', 0)\n"
    "O_NONBLOCK = getattr(os, 'O_NONBLOCK', 0)\n"
    "def _open_rel(parent_fd, parts):\n"
    "    cur_fd = os.dup(parent_fd)\n"
    "    try:\n"
    "        for i, part in enumerate(parts):\n"
    "            if part in ('', '.'):\n"
    "                continue\n"
    "            if part == '..' or '/' in part:\n"
    "                raise PermissionError('traversal')\n"
    "            nxt = os.open(part, os.O_RDONLY | O_NOFOLLOW | O_NONBLOCK, dir_fd=cur_fd)\n"
    "            os.close(cur_fd)\n"
    "            cur_fd = nxt\n"
    "            if i < len(parts) - 1 and not stat.S_ISDIR(os.fstat(cur_fd).st_mode):\n"
    "                raise NotADirectoryError(part)\n"
    "        return cur_fd\n"
    "    except Exception:\n"
    "        os.close(cur_fd)\n"
    "        raise\n"
    "def _add_fd(tf, fd, arc_path):\n"
    "    st = os.fstat(fd)\n"
    "    if stat.S_ISDIR(st.st_mode):\n"
    "        try:\n"
    "            names = sorted(os.listdir(fd))\n"
    "            ti = tarfile.TarInfo(name=arc_path)\n"
    "            ti.type = tarfile.DIRTYPE\n"
    "            ti.mode = stat.S_IMODE(st.st_mode)\n"
    "            ti.mtime = int(st.st_mtime)\n"
    "            tf.addfile(ti)\n"
    "            for name in names:\n"
    "                try:\n"
    "                    child_fd = os.open(name, os.O_RDONLY | O_NOFOLLOW | O_NONBLOCK, dir_fd=fd)\n"
    "                except OSError as exc:\n"
    "                    if exc.errno in (errno.ELOOP, errno.ENOENT):\n"
    "                        continue\n"
    "                    raise\n"
    "                child_arc = name if arc_path == '.' else f'{arc_path}/{name}'\n"
    "                _add_fd(tf, child_fd, child_arc)\n"
    "        finally:\n"
    "            os.close(fd)\n"
    "    elif stat.S_ISREG(st.st_mode):\n"
    "        ti = tarfile.TarInfo(name=arc_path)\n"
    "        ti.size = st.st_size\n"
    "        ti.mode = stat.S_IMODE(st.st_mode)\n"
    "        ti.mtime = int(st.st_mtime)\n"
    "        with os.fdopen(fd, 'rb') as fh:\n"
    "            tf.addfile(ti, fh)\n"
    "    else:\n"
    "        os.close(fd)\n"
    "        raise PermissionError('non-regular file rejected')\n"
    "work_parent, repo_name, rel = sys.argv[1], sys.argv[2], sys.argv[3]\n"
    "if not repo_name or repo_name in ('.', '..') or '/' in repo_name:\n"
    "    sys.exit(2)\n"
    "try:\n"
    "    parent_fd = os.open(work_parent, os.O_RDONLY | O_NOFOLLOW | O_NONBLOCK)\n"
    "    if not stat.S_ISDIR(os.fstat(parent_fd).st_mode):\n"
    "        os.close(parent_fd)\n"
    "        sys.exit(2)\n"
    "except OSError as exc:\n"
    "    sys.exit(2 if exc.errno == errno.ELOOP else 3)\n"
    "rel_parts = [] if rel == '.' else [p for p in rel.split('/') if p not in ('', '.')]\n"
    "parts = [repo_name] + rel_parts\n"
    "try:\n"
    "    target_fd = _open_rel(parent_fd, parts)\n"
    "except PermissionError:\n"
    "    os.close(parent_fd)\n"
    "    sys.exit(2)\n"
    "except OSError as exc:\n"
    "    os.close(parent_fd)\n"
    "    if exc.errno == errno.ELOOP:\n"
    "        sys.exit(2)\n"
    "    sys.exit(3)\n"
    "os.close(parent_fd)\n"
    "buf = io.BytesIO()\n"
    "arc = '.' if not rel_parts else '/'.join(rel_parts)\n"
    "try:\n"
    "    with tarfile.open(fileobj=buf, mode='w', dereference=False) as tf:\n"
    "        _add_fd(tf, target_fd, arc)\n"
    "except PermissionError:\n"
    "    sys.exit(2)\n"
    "sys.stdout.write(base64.b64encode(buf.getvalue()).decode('ascii'))\n"
)


def error_envelope(code: str, message: str) -> dict[str, str]:
    """Build a uniform runner-v1 error response payload."""
    return {"error": code, "message": message}


def valid_box_name(name: Any) -> bool:
    """Check whether name matches cmd/box validBox."""
    return isinstance(name, str) and bool(VALID_BOX_RE.match(name))


def valid_ref(ref: Any) -> bool:
    """Check whether ref matches YYYYMMDD-HHMMSS-<hex>."""
    return isinstance(ref, str) and bool(VALID_REF_RE.match(ref))


def valid_job_id(job_id: Any) -> bool:
    """Check whether job_id matches cmd/box validJob."""
    return isinstance(job_id, str) and bool(VALID_JOB_ID_RE.match(job_id))


def _is_int(value: Any) -> bool:
    return isinstance(value, int) and not isinstance(value, bool)


def _is_finite_number(value: Any) -> bool:
    return isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value)


_INT_QUERY_RE = re.compile(r"^-?[0-9]+$")


def parse_int_query(
    raw: str | None,
    name: str,
    default: int,
    *,
    min_value: int = 0,
    max_value: int | None = None,
) -> int:
    """Parse an integer query parameter or raise ValueError for 400 invalid responses.

    Missing (`None`) yields `default`; explicit empty (`""`) raises `ValueError`.
    """
    if raw is None:
        return default
    if not isinstance(raw, str) or not _INT_QUERY_RE.match(raw):
        raise ValueError(f"{name} must be an integer.")
    val = int(raw)
    if val < min_value:
        raise ValueError(f"{name} must be >= {min_value}.")
    if max_value is not None:
        return min(val, max_value)
    return val


def build_clean_env(
    base_env: Mapping[str, str],
    user_env: Mapping[str, str] | None = None,
) -> dict[str, str]:
    """Build a subprocess env from allowlisted base vars plus user spec.env.

    Prevents leaking Modal runtime tokens (MODAL_*) or host credentials to job commands.
    """
    clean = {k: str(base_env[k]) for k in SAFE_ENV_KEYS if k in base_env}
    if user_env:
        for k, v in user_env.items():
            clean[str(k)] = str(v)
    return clean


def normalize_config(raw: Mapping[str, Any] | None = None) -> dict[str, Any]:
    """Merge partial/stored config with DEFAULT_CONFIG."""
    cfg = dict(DEFAULT_CONFIG)
    if raw:
        for k, v in raw.items():
            if k in cfg and v is not None:
                cfg[k] = v
    return cfg


def public_config(config: Mapping[str, Any]) -> dict[str, Any]:
    """Return the mutable runner-v1 config view matching config.json."""
    cfg = normalize_config(config)
    return {k: cfg[k] for k in CONFIG_RESPONSE_KEYS}


def validate_config_update(
    current: Mapping[str, Any], patch: Any
) -> tuple[bool, int, str, str, dict[str, Any] | None]:
    """Validate PUT /v1/config payload and return (ok, status, err_code, message, merged_config)."""
    if not isinstance(patch, Mapping):
        return False, 400, "invalid", "Config body must be a JSON object.", None

    unknown = sorted(k for k in patch if k not in MUTABLE_CONFIG_KEYS)
    if unknown:
        return False, 400, "invalid", f"Unknown config key(s): {', '.join(unknown)}.", None

    merged = normalize_config(current)
    for key, val in patch.items():
        if key in ("capUSD", "creditUSD"):
            if not _is_finite_number(val) or val < 0:
                return False, 400, "invalid", f"{key} must be a non-negative number.", None
            merged[key] = float(val)
        elif key == "warnAt":
            if not _is_finite_number(val) or val < 0 or val > 1:
                return False, 400, "invalid", "warnAt must be between 0 and 1.", None
            merged[key] = float(val)
        elif key == "maxConcurrent":
            if not _is_int(val) or val < 1 or val > 100:
                return False, 400, "invalid", "maxConcurrent must be an integer between 1 and 100.", None
            merged[key] = val
        elif key == "maxTimeoutSec":
            if not _is_int(val) or val < 1 or val > MAX_SANDBOX_LIFETIME_SEC:
                return (
                    False,
                    400,
                    "invalid",
                    f"maxTimeoutSec must be an integer between 1 and {MAX_SANDBOX_LIFETIME_SEC}.",
                    None,
                )
            merged[key] = val
        elif key == "keepSec":
            if not _is_int(val) or val < 0 or val > MAX_SANDBOX_LIFETIME_SEC:
                return (
                    False,
                    400,
                    "invalid",
                    f"keepSec must be an integer between 0 and {MAX_SANDBOX_LIFETIME_SEC}.",
                    None,
                )
            merged[key] = val
        elif key == "mode":
            if val not in MODES:
                return False, 400, "invalid", "mode must be 'function' or 'sandbox'.", None
            merged[key] = val
        elif key == "gpuType":
            if not isinstance(val, str) or val not in GPU_RATES_USD_PER_SEC:
                return (
                    False,
                    400,
                    "invalid",
                    f"Unsupported gpuType {val!r}; expected one of {', '.join(GPU_RATES_USD_PER_SEC)}.",
                    None,
                )
            merged[key] = val

    if merged["mode"] == "sandbox" and int(merged["maxTimeoutSec"]) + int(merged["keepSec"]) > MAX_SANDBOX_LIFETIME_SEC:
        return (
            False,
            400,
            "timeout_cap",
            f"Sandbox maxTimeoutSec ({merged['maxTimeoutSec']}) + keepSec ({merged['keepSec']}) "
            f"exceeds Modal's {MAX_SANDBOX_LIFETIME_SEC}s limit.",
            None,
        )

    return True, 200, "", "", merged


def _valid_source_revision(source: Any) -> bool:
    if not isinstance(source, Mapping):
        return False
    snap = source.get("snapshotCommit")
    commit = source.get("commit", "")
    dirty = source.get("dirty")
    if not isinstance(snap, str) or not VALID_HEX_OID_RE.match(snap):
        return False
    if not isinstance(commit, str):
        return False
    if commit == "":
        return dirty is None
    if not VALID_HEX_OID_RE.match(commit):
        return False
    return dirty is None or isinstance(dirty, bool)


def validate_spec(
    spec: Any,
    config: Mapping[str, Any] | None = None,
    *,
    deployed_gpu_type: str | None = None,
) -> tuple[bool, int, str, str, dict[str, Any] | None]:
    """Validate a runner-v1 job spec and return normalized fields.

    Returns (ok, status_code, error_code, message, normalized_spec).
    """
    cfg = normalize_config(config)
    if not isinstance(spec, Mapping):
        return False, 400, "invalid", "Job spec must be a JSON object.", None

    job_id = spec.get("id")
    repo = spec.get("repo")
    ref = spec.get("ref")
    cmd = spec.get("cmd")
    size = spec.get("size")

    if not valid_job_id(job_id):
        return False, 400, "invalid", "Invalid or missing job id; expected <repo>.<YYYYMMDD-HHMMSS-hex>.", None
    if not valid_box_name(repo):
        return False, 400, "invalid", "Invalid or missing repo name.", None
    if not valid_ref(ref):
        return False, 400, "invalid", "Invalid or missing bundle ref.", None
    if job_id != f"{repo}.{ref}":
        return False, 400, "invalid", "Job id must match <repo>.<ref>.", None

    if not isinstance(cmd, list) or len(cmd) == 0 or not all(isinstance(c, str) for c in cmd):
        return False, 400, "invalid", "cmd must be a non-empty list of strings.", None
    if cmd[0] == "":
        return False, 400, "invalid", "cmd[0] must not be empty.", None

    if not isinstance(size, str) or size not in SIZES:
        return (
            False,
            400,
            "invalid",
            f"Invalid size {size!r}; expected one of {', '.join(SIZE_ORDER)}.",
            None,
        )

    raw_env = spec.get("env")
    if raw_env is None:
        env: dict[str, str] = {}
    elif isinstance(raw_env, Mapping) and all(
        isinstance(k, str) and k != "" and isinstance(v, str) for k, v in raw_env.items()
    ):
        env = dict(raw_env)
    else:
        return False, 400, "invalid", "env must be a string-to-string map.", None

    max_timeout = int(cfg["maxTimeoutSec"])
    raw_timeout = spec.get("timeoutSec", 0)
    if raw_timeout is None:
        raw_timeout = 0
    if not _is_int(raw_timeout) or raw_timeout < 0:
        return False, 400, "invalid", "timeoutSec must be a non-negative integer.", None
    if raw_timeout > max_timeout:
        return (
            False,
            400,
            "timeout_cap",
            f"Requested timeoutSec ({raw_timeout}) exceeds runner maxTimeoutSec ({max_timeout}).",
            None,
        )
    timeout_sec = max_timeout if raw_timeout == 0 else raw_timeout

    reason = spec.get("reason", "")
    if reason is None:
        reason = ""
    if not isinstance(reason, str):
        return False, 400, "invalid", "reason must be a string.", None

    report_cmd = spec.get("reportCmd", "")
    if not isinstance(report_cmd, str):
        return False, 400, "invalid", "reportCmd must be a string.", None

    source = spec.get("source")
    if source is not None and not _valid_source_revision(source):
        return False, 400, "invalid", "source must be a valid SourceRevision.", None

    mode = spec.get("mode")
    if mode is None:
        mode = cfg["mode"]
    elif mode not in MODES:
        return False, 400, "invalid", "mode must be 'function' or 'sandbox'.", None

    keep_sec = int(cfg.get("keepSec", 0))
    if mode == "sandbox" and timeout_sec + keep_sec > MAX_SANDBOX_LIFETIME_SEC:
        return (
            False,
            400,
            "timeout_cap",
            f"Sandbox timeoutSec ({timeout_sec}) + keepSec ({keep_sec}) exceeds Modal's "
            f"{MAX_SANDBOX_LIFETIME_SEC}s sandbox limit.",
            None,
        )

    gpu_type = spec.get("gpuType")
    if gpu_type is None:
        gpu_type = cfg.get("gpuType", DEFAULT_GPU_TYPE)
    elif not isinstance(gpu_type, str) or gpu_type not in GPU_RATES_USD_PER_SEC:
        return (
            False,
            400,
            "invalid",
            f"Unsupported gpuType {gpu_type!r}; expected one of {', '.join(GPU_RATES_USD_PER_SEC)}.",
            None,
        )
    if mode == "function" and size == "gpu" and deployed_gpu_type:
        gpu_type = deployed_gpu_type

    normalized: dict[str, Any] = {
        "id": job_id,
        "repo": repo,
        "ref": ref,
        "cmd": list(cmd),
        "env": env,
        "timeoutSec": timeout_sec,
        "size": size,
        "reason": reason,
        "mode": mode,
        "gpuType": gpu_type,
        "reportCmd": report_cmd,
    }
    if source is not None:
        normalized["source"] = {
            "commit": source["commit"],
            "dirty": source["dirty"],
            "snapshotCommit": source["snapshotCommit"],
        }
    return True, 200, "", "", normalized


def estimate_job_cost(
    size: str,
    duration_sec: float,
    mode: str = "function",
    gpu_type: str = DEFAULT_GPU_TYPE,
    meter: Mapping[str, Any] | None = None,
) -> dict[str, float | int]:
    """Calculate Modal compute cost for a job run.

    1x Function: cpu_cores * sec * cpu_rate + mem_gib * sec * mem_rate (+ gpu_rate * sec), with
    what `meter` (JobMeter) measured for the seconds it covers, and the job's limits for the rest.
    3x Sandbox: CPU and memory rates are multiplied by SANDBOX_CPU_MEM_MULTIPLIER (3.0); GPU stays 1x.
    """
    if size not in SIZES:
        raise ValueError(f"unknown size {size!r}")
    if mode not in MODES:
        raise ValueError(f"unknown mode {mode!r}")
    if gpu_type not in GPU_RATES_USD_PER_SEC:
        raise ValueError(f"unknown gpu_type {gpu_type!r}")

    sec = max(0.0, float(duration_sec))
    spec = SIZES[size]
    mult = SANDBOX_CPU_MEM_MULTIPLIER if mode == "sandbox" else 1.0

    # The job's container is billed from its boot, and a Function's for its scaledown window
    # after; a Sandbox is terminated when it ends. A sandbox job also bills its supervisor
    # Function, which starts first and scales down after (#362).
    billed = sec + CONTAINER_BOOT_SEC + (SCALEDOWN_SEC if mode == "function" else 0.0)
    cpu_core_sec = spec.cpu_cores * billed
    mem_gib_sec = spec.mem_gib * JOB_MEMORY_LIMIT_FACTOR * billed
    cpu_sec = spec.cpu_cores * sec
    if meter and mode == "function":
        # The container is idle while it boots and scales down, so those cost its reservation.
        idle = billed - sec
        unmetered = max(0.0, sec - float(meter["sec"]))
        cpu_sec = float(meter["cpuSec"]) + spec.cpu_cores * unmetered
        cpu_core_sec = cpu_sec + job_cpu(size)[0] * idle
        mem_gib_sec = (
            float(meter["memGiBSec"])
            + spec.mem_gib * JOB_MEMORY_LIMIT_FACTOR * unmetered
            + job_memory(size)[0] / 1024.0 * idle
        )
    cpu_cost = cpu_core_sec * CPU_CORE_SEC_USD * mult
    mem_cost = mem_gib_sec * MEM_GIB_SEC_USD * mult
    gpu_cost = GPU_RATES_USD_PER_SEC[gpu_type] * billed if spec.gpu else 0.0
    supervisor_cost = (
        function_cost_usd(
            SUPERVISOR_CPU_CORES, SUPERVISOR_MEMORY_LIMIT_MIB, sec + SUPERVISOR_START_SEC + SCALEDOWN_SEC
        )
        if mode == "sandbox"
        else 0.0
    )

    total_usd = round(cpu_cost + mem_cost + gpu_cost + supervisor_cost, 6)
    gpu_sec: float | int = round(sec, 3) if spec.gpu else 0
    return {
        "usd": total_usd,
        "cpuSec": round(cpu_sec, 3),
        "gpuSec": gpu_sec,
    }


# What Modal bills over the CPU a container's own cgroup counts, which leaves out its sandbox's
# (gVisor's) own work. Three busy medium jobs, 2026-12-24: 1.23 building Go, 1.24 starting processes,
# 1.51 installing npm packages, each with the few seconds of the container's start.
CPU_USE_FACTOR = 1.5


class JobMeter:
    """What Modal bills a Function job for: at each moment, the higher of its request and its use.

    The use comes from the container's cgroup v1 files, which Modal's containers have (there are
    no v2 ones, 2026-12-24), the CPU raised by CPU_USE_FACTOR. `earlier` is what an attempt before
    a preemption measured. Seconds it couldn't measure are left out, and estimate_job_cost charges
    them at the job's limits.
    """

    def __init__(
        self,
        size: str,
        earlier: Mapping[str, Any] | None = None,
        *,
        cgroup: str | os.PathLike[str] = "/sys/fs/cgroup",
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self._cpu_request, self._cpu_limit = job_cpu(size)
        self._mem_request = job_memory(size)[0] / 1024.0
        self._cgroup = Path(cgroup)
        self._clock = clock
        start = earlier or {}
        self._sec = float(start.get("sec", 0.0))
        self._cpu_sec = float(start.get("cpuSec", 0.0))
        self._mem_gib_sec = float(start.get("memGiBSec", 0.0))
        self._last = self._read()
        if self._last is None:
            print(f"[box] warning: no CPU or memory reading under {cgroup}: the job is charged at its limits", file=sys.stderr)

    def _read(self) -> tuple[float, float, float] | None:
        try:
            cpu_ns = int((self._cgroup / "cpuacct/cpuacct.usage").read_text())
            mem = int((self._cgroup / "memory/memory.usage_in_bytes").read_text())
        except (OSError, ValueError):
            return None
        return self._clock(), cpu_ns / 1e9, mem / 1024**3

    def sample(self) -> dict[str, float] | None:
        """Count the time since the last sample, and return the totals (None before there are any)."""
        now, last = self._read(), self._last
        self._last = now
        if now is not None and last is not None:
            sec = now[0] - last[0]
            self._sec += sec
            used = min(self._cpu_limit * sec, (now[1] - last[1]) * CPU_USE_FACTOR)
            self._cpu_sec += max(self._cpu_request * sec, used)
            self._mem_gib_sec += max(self._mem_request, last[2], now[2]) * sec
        if self._sec <= 0:
            return None
        return {
            "sec": round(self._sec, 3),
            "cpuSec": round(self._cpu_sec, 3),
            "memGiBSec": round(self._mem_gib_sec, 3),
        }


def function_cost_usd(cpu_cores: float, memory_mib: float, duration_sec: float) -> float:
    """Modal's 1x Function rate for a container reserving `cpu_cores` and `memory_mib`."""
    sec = max(0.0, float(duration_sec))
    return cpu_cores * sec * CPU_CORE_SEC_USD + (memory_mib / 1024.0) * sec * MEM_GIB_SEC_USD


RUNNER_COST_PREFIX = "_runner-"


def runner_cost_id(container: str, task_id: str) -> str:
    """The ledger ID under which one of the runner's own containers records its spend."""
    safe = re.sub(r"[^a-z0-9-]", "-", task_id.lower())[:64] or "unknown"
    return f"{RUNNER_COST_PREFIX}{container}-{safe}"


def container_cost_by_month(
    started: datetime,
    now: datetime,
    cpu_cores: float,
    memory_mib: float,
    ahead_sec: float = OVERHEAD_AHEAD_SEC,
) -> dict[str, float]:
    """A container's spend from `started` to `now + ahead_sec`, split by UTC month."""
    start = utc_now(started)
    end = utc_now(now).timestamp() + max(0.0, ahead_sec)
    out: dict[str, float] = {}
    cur = start.timestamp()
    while cur < end:
        at = datetime.fromtimestamp(cur, tz=timezone.utc)
        if at.month == 12:
            nxt = datetime(at.year + 1, 1, 1, tzinfo=timezone.utc).timestamp()
        else:
            nxt = datetime(at.year, at.month + 1, 1, tzinfo=timezone.utc).timestamp()
        seg_end = min(end, nxt)
        out[month_key(at)] = round(function_cost_usd(cpu_cores, memory_mib, seg_end - cur), 6)
        cur = seg_end
    return out


def write_cost_record(
    costs_root: str | os.PathLike[str],
    month: str,
    job_id: str,
    usd: float,
    *,
    settled_at: str | None = None,
) -> Path:
    """Atomically persist one job's monthly spend record under `<costs_root>/<month>/<job_id>.json`."""
    month_dir = Path(costs_root) / month
    month_dir.mkdir(parents=True, exist_ok=True)
    target = month_dir / f"{job_id}.json"
    tmp = month_dir / f".{job_id}.tmp.{os.getpid()}"
    payload = {"jobId": job_id, "month": month, "usd": round(float(usd), 6)}
    if settled_at:
        payload["settledAt"] = settled_at
    tmp.write_text(json.dumps(payload), encoding="utf-8")
    os.replace(tmp, target)
    return target


def read_monthly_costs(costs_root: str | os.PathLike[str], month: str) -> dict[str, float]:
    """Read all persisted monthly cost records for `month` keyed by `cost:{month}:{job_id}`."""
    month_dir = Path(costs_root) / month
    if not month_dir.is_dir():
        return {}
    out: dict[str, float] = {}

    def read(entry: Path) -> Any:
        try:
            return json.loads(entry.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            return None

    # A new container fetches each file over the network: 190 of them took 4.3 s one by one (#648).
    entries = [e for e in month_dir.iterdir() if not e.name.startswith(".") and e.suffix == ".json"]
    with ThreadPoolExecutor(READ_THREADS) as pool:
        records = list(pool.map(read, entries))
    for entry, data in zip(entries, records):
        if isinstance(data, Mapping) and _is_finite_number(data.get("usd")):
            job_id = str(data.get("jobId") or entry.stem)
            out[cost_entry_key(month, job_id)] = float(data["usd"])
    return out


def _running_elapsed_sec(job: Mapping[str, Any], now: datetime) -> float:
    started = parse_rfc3339(job.get("startedAt"))
    if started is None:
        return 0.0
    return max(0.0, (utc_now(now) - started).total_seconds())


def _is_kept_sandbox(job: Mapping[str, Any], now: datetime) -> bool:
    if job.get("mode") != "sandbox" or job.get("state") != "done":
        return False
    keep_until = parse_rfc3339(job.get("keepUntil"))
    return keep_until is not None and utc_now(now) <= keep_until


def compute_budget(state: Mapping[str, Any], now: datetime | None = None) -> dict[str, Any]:
    """Compute the monthly budget snapshot from state (settled costs + active/kept spend)."""
    ts = utc_now(now)
    cfg = normalize_config(state.get("config"))
    month = month_key(ts)
    costs = state.get("costs") or {}
    prefix = f"cost:{month}:"

    if "spentUSD" in state and state["spentUSD"] is not None:
        spent_usd = float(state["spentUSD"])
    else:
        spent_usd = sum(
            float(v)
            for k, v in costs.items()
            if (k == month or k.startswith(prefix) or ":" not in k)
        )

    if "runningUSD" in state and state["runningUSD"] is not None:
        running_usd = float(state["runningUSD"])
    else:
        jobs = state.get("jobs") or {}
        job_iter = jobs.values() if isinstance(jobs, Mapping) else jobs
        running_usd = 0.0
        for job in job_iter:
            job_id = job.get("id", "")
            if cost_entry_key(month, job_id) in costs:
                continue
            if job.get("state") == "running" or _is_kept_sandbox(job, ts):
                est = estimate_job_cost(
                    job.get("size", "medium"),
                    _running_elapsed_sec(job, ts),
                    job.get("mode", "function"),
                    job.get("gpuType", cfg.get("gpuType", DEFAULT_GPU_TYPE)),
                    job.get("meter"),
                )
                running_usd += float(est["usd"])

    return {
        "month": month,
        "spentUSD": round(spent_usd, 6),
        "runningUSD": round(running_usd, 6),
        "capUSD": cfg["capUSD"],
        "creditUSD": cfg["creditUSD"],
        "warnAt": cfg["warnAt"],
    }


def count_active_jobs(state: Mapping[str, Any]) -> int:
    """Count queued and running jobs in state."""
    if "running" in state and state["running"] is not None:
        return int(state["running"])
    jobs = state.get("jobs") or {}
    job_iter = jobs.values() if isinstance(jobs, Mapping) else jobs
    return sum(1 for j in job_iter if j.get("state") in ACTIVE_STATES)


def check_admission(
    state: Mapping[str, Any],
    spec: Mapping[str, Any],
    now: datetime | None = None,
) -> tuple[bool, int, str, str]:
    """Enforce runner-v1 pause, monthly spend cap, and concurrency limits.

    Returns (ok, status_code, error_code, message).
    """
    del spec  # Reserved for per-size or GPU admission checks if needed later.
    cfg = normalize_config(state.get("config"))
    if bool(state.get("paused", False)):
        return False, 423, "paused", "Runner is paused; not accepting new jobs."

    budget = compute_budget(state, now)
    cap_usd = float(cfg["capUSD"])
    if budget["spentUSD"] + budget["runningUSD"] >= cap_usd:
        return False, 402, "budget", f"Monthly spend cap (${cap_usd:.2f}) reached."

    active = count_active_jobs(state)
    max_conc = int(cfg["maxConcurrent"])
    if active >= max_conc:
        return False, 409, "busy", f"Runner is at maxConcurrent ({active}/{max_conc})."

    return True, 200, "", ""


def build_probe_response(state: Mapping[str, Any], now: datetime | None = None) -> dict[str, Any]:
    """Build GET /v1/probe response matching docs/protocol/runner-v1/probe.json."""
    cfg = normalize_config(state.get("config"))
    return {
        "protocol": PROTOCOL_VERSION,
        "sizes": list(SIZE_ORDER),
        "running": count_active_jobs(state),
        "maxConcurrent": int(cfg["maxConcurrent"]),
        "paused": bool(state.get("paused", False)),
        "maxTimeoutSec": int(cfg["maxTimeoutSec"]),
        "budget": compute_budget(state, now),
    }


def compute_tail(data: bytes, limit: int = TAIL_BYTES) -> str:
    """Decode the trailing `limit` bytes of log output cleanly as UTF-8."""
    if not data:
        return ""
    slice_bytes = data[-limit:]
    if len(data) > limit:
        # Skip up to 3 leading UTF-8 continuation bytes (10xxxxxx) after truncation.
        skip = 0
        while skip < min(3, len(slice_bytes)) and (slice_bytes[skip] & 0xC0) == 0x80:
            skip += 1
        if skip:
            slice_bytes = slice_bytes[skip:]
    return slice_bytes.decode("utf-8", errors="replace")


def read_log_tail(log_file: str | os.PathLike[str]) -> tuple[int, str]:
    """A log's size and compute_tail of it, reading only its last TAIL_BYTES + 1 bytes.

    The job loop calls this every few seconds, so reading the whole file made each call cost
    the log's size in RAM and time (a 100 MiB log: 81 ms and 100 MiB a call, 2026-12-20).
    """
    try:
        with open(log_file, "rb") as fh:
            size = os.fstat(fh.fileno()).st_size
            # One byte past the tail tells compute_tail the log was cut.
            want = min(size, TAIL_BYTES + 1)
            fh.seek(size - want)
            data = fh.read(want)
    except FileNotFoundError:
        return 0, ""
    return size, compute_tail(data)


def read_log_slice(log_file: str | os.PathLike[str], offset: int, limit: int) -> tuple[bytes, int]:
    """At most `limit` bytes of a log from `offset`, and the log's size then (0 when missing)."""
    try:
        with open(log_file, "rb") as fh:
            size = os.fstat(fh.fileno()).st_size
            if offset >= size:
                return b"", size
            fh.seek(offset)
            return fh.read(min(limit, size - offset)), size
    except FileNotFoundError:
        return b"", 0


def build_job_response(
    job: Mapping[str, Any],
    state: Mapping[str, Any],
    now: datetime | None = None,
    *,
    with_report: bool = False,
) -> dict[str, Any]:
    """Build a runner-v1 Job JSON object matching job-done.json / job-list.json."""
    ts = utc_now(now)
    cfg = normalize_config(state.get("config"))
    mode = job.get("mode", cfg["mode"])
    size = job.get("size", "medium")
    gpu_type = job.get("gpuType", cfg.get("gpuType", DEFAULT_GPU_TYPE))

    if job.get("state") == "running" or _is_kept_sandbox(job, ts):
        cost = estimate_job_cost(size, _running_elapsed_sec(job, ts), mode, gpu_type, job.get("meter"))
    elif job.get("cost") is not None:
        cost = dict(job["cost"])
    else:
        cost = {"usd": 0.0, "cpuSec": 0.0, "gpuSec": 0}

    out = {
        "id": job["id"],
        "state": job["state"],
        "exit": job.get("exit"),
        "attempt": int(job.get("attempt", 1)),
        "startedAt": job.get("startedAt"),
        "endedAt": job.get("endedAt"),
        "logBytes": int(job.get("logBytes", 0)),
        "tail": job.get("tail", ""),
        "mode": mode,
        "cost": cost,
        "budget": compute_budget(state, ts),
    }
    if with_report and job.get("report"):
        out["report"] = job["report"]
    return out


def build_log_chunk(
    data: bytes | str,
    offset: int = 0,
    limit: int = MAX_LOG_CHUNK,
    *,
    paused: bool = False,
    stopped: bool = False,
    total_bytes: int | None = None,
) -> dict[str, Any]:
    """Build a dash.LogChunk JSON object matching docs/protocol/runner-v1/log-chunk.json.

    With total_bytes, data is already the slice that starts at offset (read_log_slice) and
    total_bytes is the whole log's size; without it, data is the whole log.
    """
    raw = data.encode("utf-8") if isinstance(data, str) else bytes(data)
    if offset < 0:
        raise ValueError("offset must be non-negative")
    clamped_limit = max(1, min(int(limit), MAX_LOG_CHUNK))
    if total_bytes is None:
        total = len(raw)
        chunk = raw[offset : offset + clamped_limit]
    else:
        total = int(total_bytes)
        chunk = raw[:clamped_limit]
    next_offset = offset + len(chunk)

    try:
        text = chunk.decode("utf-8", errors="strict")
        valid_utf8 = True
    except UnicodeDecodeError:
        text = chunk.decode("utf-8", errors="replace")
        valid_utf8 = False

    payload: dict[str, Any] = {
        "offset": next_offset,
        "data": text,
        "eof": next_offset >= total,
        "paused": bool(paused),
    }
    if stopped:
        payload["stopped"] = True
    if total > 0:
        payload["logBytes"] = total
    if not valid_utf8:
        payload["dataBase64"] = base64.b64encode(chunk).decode("ascii")
    return payload


def sanitize_rel_path(rel_path: Any, root: str | os.PathLike[str] | None = None) -> str:
    """Validate and normalize a relative path for /v1/jobs/{id}/file?path=rel.

    Rejects empty paths, NUL bytes, backslashes, absolute paths, Windows drive paths,
    `..` traversal segments, and (when `root` is provided) symlink escapes outside `root`.
    """
    if not isinstance(rel_path, str) or not rel_path:
        raise ValueError("path must be a non-empty relative path")
    if "\x00" in rel_path:
        raise ValueError("path must not contain NUL bytes")
    if "\\" in rel_path:
        raise ValueError("path must use POSIX forward slashes")

    posix = PurePosixPath(rel_path)
    win = PureWindowsPath(rel_path)
    if posix.is_absolute() or win.is_absolute() or win.drive:
        raise ValueError("absolute paths are not allowed")

    clean_parts: list[str] = []
    for part in rel_path.split("/"):
        if part in ("", "."):
            continue
        if part == "..":
            raise ValueError("parent traversal ('..') is not allowed")
        clean_parts.append(part)

    normalized = "/".join(clean_parts) if clean_parts else "."

    if root is not None:
        root_real = os.path.realpath(os.fspath(root))
        raw_target = root_real if not clean_parts else os.path.join(root_real, *clean_parts)
        target_real = os.path.realpath(raw_target)
        if target_real != root_real and not target_real.startswith(root_real + os.sep):
            raise ValueError("path escapes workspace via symlink")

    return normalized


def create_safe_tar_bytes(root: str | os.PathLike[str], rel_path: str) -> bytes:
    """Atomically validate `rel_path` under `root` and build a tar archive without flag injection."""
    norm = sanitize_rel_path(rel_path, root=root)
    root_real = os.path.realpath(os.fspath(root))
    raw_target = root_real if norm == "." else os.path.join(root_real, *norm.split("/"))
    if not os.path.lexists(raw_target):
        raise FileNotFoundError(norm)
    target_real = os.path.realpath(raw_target)
    if target_real != root_real and not target_real.startswith(root_real + os.sep):
        raise ValueError("path escapes workspace via symlink")
    if not os.path.exists(target_real):
        raise FileNotFoundError(norm)

    def _filter(ti: tarfile.TarInfo) -> tarfile.TarInfo | None:
        if ti.issym():
            parent = os.path.dirname(os.path.join(root_real, ti.name))
            link_dest = os.path.realpath(os.path.join(parent, ti.linkname))
            if link_dest != root_real and not link_dest.startswith(root_real + os.sep):
                return None
        return ti

    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w", dereference=False) as tf:
        tf.add(target_real, arcname=norm, recursive=True, filter=_filter)
    return buf.getvalue()


def new_job_record(spec: Mapping[str, Any], now: datetime | None = None) -> dict[str, Any]:
    """Create an initial queued job record from a validated spec."""
    ts = format_rfc3339(utc_now(now))
    return {
        "id": spec["id"],
        "repo": spec["repo"],
        "ref": spec["ref"],
        "cmd": list(spec["cmd"]),
        "env": dict(spec.get("env") or {}),
        "timeoutSec": int(spec["timeoutSec"]),
        "size": spec["size"],
        "reason": spec.get("reason", ""),
        "source": spec.get("source"),
        "mode": spec["mode"],
        "gpuType": spec.get("gpuType", DEFAULT_GPU_TYPE),
        "reportCmd": spec.get("reportCmd", ""),
        "state": "queued",
        "exit": None,
        "attempt": 1,
        "createdAt": ts,
        "startedAt": None,
        "endedAt": None,
        "logBytes": 0,
        "tail": "",
        "cost": {"usd": 0.0, "cpuSec": 0.0, "gpuSec": 0},
        "sandboxId": None,
        "keepUntil": None,
        "errorMessage": None,
    }


def transition_job(
    job: MutableMapping[str, Any],
    new_state: str,
    *,
    now: datetime | None = None,
    exit_code: int | None = None,
    attempt: int | None = None,
    log_bytes: int | None = None,
    tail: str | None = None,
    keep_sec: int = 0,
    error_message: str | None = None,
) -> MutableMapping[str, Any]:
    """Transition a job record along valid runner-v1 state edges."""
    if new_state not in ALL_STATES:
        raise ValueError(f"unknown state {new_state!r}")

    current = job.get("state")
    if current in TERMINAL_STATES:
        raise ValueError(f"cannot transition terminal job from {current!r} to {new_state!r}")
    if current == "running" and new_state == "queued":
        raise ValueError("cannot transition job from 'running' back to 'queued'")

    ts = utc_now(now)
    ts_str = format_rfc3339(ts)

    if new_state == "running":
        if job.get("startedAt") is None:
            job["startedAt"] = ts_str
        if attempt is not None:
            job["attempt"] = int(attempt)
    elif new_state in TERMINAL_STATES:
        if job.get("startedAt") is None and new_state == "done":
            job["startedAt"] = ts_str
        job["endedAt"] = ts_str
        if new_state == "cancelled":
            job["exit"] = 137 if exit_code is None else int(exit_code)
        elif exit_code is not None:
            job["exit"] = int(exit_code)

        started = parse_rfc3339(job.get("startedAt"))
        duration = max(0.0, (ts - started).total_seconds()) if started else 0.0
        job["cost"] = estimate_job_cost(
            job.get("size", "medium"),
            duration,
            job.get("mode", "function"),
            job.get("gpuType", DEFAULT_GPU_TYPE),
            job.get("meter"),
        )
        if job.get("mode") == "sandbox" and keep_sec > 0 and new_state == "done":
            keep_dt = datetime.fromtimestamp(ts.timestamp() + keep_sec, tz=timezone.utc)
            job["keepUntil"] = format_rfc3339(keep_dt)

    if log_bytes is not None:
        job["logBytes"] = int(log_bytes)
    if tail is not None:
        job["tail"] = tail
    if error_message is not None:
        job["errorMessage"] = error_message
    job["state"] = new_state
    return job


def apply_cancellation_tombstone(
    rec: Mapping[str, Any],
    cancelled: bool,
) -> dict[str, Any]:
    """Ensure an immutable cancellation tombstone overrides any racing worker status."""
    out = dict(rec)
    if cancelled and out.get("state") != "cancelled":
        out["state"] = "cancelled"
        out["exit"] = 137
        if out.get("endedAt") is None:
            out["endedAt"] = format_rfc3339(utc_now())
    return out


def read_volume_state(
    jobs_root: str | os.PathLike[str],
    costs_root: str | os.PathLike[str],
    *,
    now: datetime | None = None,
) -> dict[str, Any]:
    """What the Volume says: every job's ID, newest first, which have ended, and this month's spend."""
    month = month_key(now)
    ids = [p.name for p in Path(jobs_root).iterdir() if valid_job_id(p.name)]
    ids.sort(key=lambda job_id: job_id.split(".")[1], reverse=True)
    return {
        "month": month,
        "jobs": ids,
        "settled": {p.stem for p in Path(costs_root).glob("*/*.json")},
        "costs": read_monthly_costs(costs_root, month),
    }


def read_state(
    store: Mapping[str, Any],
    volume: Mapping[str, Any],
    *,
    newest: int = 0,
    cost_ids: Iterable[str] = (),
) -> dict[str, Any]:
    """The state snapshot, from read_volume_state's `volume` and the Dict entries it leads to.

    Walking a modal.Dict costs about 9 ms an entry, for its keys alone too: 4.7 s at 550 entries,
    against 0.2 s for 180 reads by key at once (measured in Modal, 2026-12-22, #648). So the job IDs
    come from the Volume, where each job has a folder from before its record is written. A job in
    the cost ledger has ended and its spend is known, so its record is left out unless it is one of
    the `newest`. The runner's own containers' spend is read from the Dict too, which may be ahead
    of the ledger; `cost_ids` names any that may not be in the ledger yet.
    """
    month = volume["month"]
    unsettled = [job_id for job_id in volume["jobs"] if job_id not in volume["settled"]]
    keys = ["config", "paused"]
    for job_id in (*volume["jobs"][:newest], *unsettled):
        keys += [job_entry_key(job_id), cancelled_entry_key(job_id)]
    keys += [cost_entry_key(month, cost_id) for cost_id in (*unsettled, *cost_ids)]
    keys += [k for k in volume["costs"] if k.startswith(cost_entry_key(month, RUNNER_COST_PREFIX))]
    keys = list(dict.fromkeys(keys))
    with ThreadPoolExecutor(READ_THREADS) as pool:
        values = list(pool.map(store.get, keys))
    entries = {k: v for k, v in zip(keys, values) if v is not None}
    return snapshot_dict_state(entries, costs=volume["costs"])


def snapshot_dict_state(
    store: Mapping[str, Any],
    *,
    costs_root: str | os.PathLike[str] | None = None,
    costs: Mapping[str, float] | None = None,
    now: datetime | None = None,
) -> dict[str, Any]:
    """Build a read-only state snapshot from the backing Dict and optional Volume cost ledger.

    The ledger is `costs`, already read, or is read from `costs_root`.
    """
    jobs: dict[str, dict[str, Any]] = {}
    spend: dict[str, float] = {}
    cancelled_ids: set[str] = set()
    for k, v in store.items():
        if isinstance(k, str):
            if k.startswith("cancelled:") and v:
                cancelled_ids.add(k[len("cancelled:") :])
            elif k.startswith("job:") and isinstance(v, Mapping):
                jobs[k[4:]] = dict(v)
            elif k.startswith("cost:") and _is_finite_number(v):
                spend[k] = float(v)
    for jid in cancelled_ids:
        if jid in jobs:
            jobs[jid] = apply_cancellation_tombstone(jobs[jid], True)
    if costs_root is not None:
        costs = read_monthly_costs(costs_root, month_key(now))
    for k, v in (costs or {}).items():
        spend[k] = max(v, spend.get(k, 0.0))
    return {
        "config": normalize_config(store.get("config")),
        "paused": bool(store.get("paused", False)),
        "jobs": jobs,
        "costs": spend,
    }


def find_existing_job(store: Mapping[str, Any], spec: Any) -> Mapping[str, Any] | None:
    """Look up an existing job by valid spec.id before config-dependent validation."""
    if not isinstance(spec, Mapping):
        return None
    job_id = spec.get("id")
    if not valid_job_id(job_id):
        return None
    existing = store.get(job_entry_key(job_id))
    return existing if isinstance(existing, Mapping) else None


def submit_job(
    store: MutableMapping[str, Any],
    spec: Any,
    now: datetime | None = None,
    *,
    costs_root: str | os.PathLike[str] | None = None,
    deployed_gpu_type: str | None = None,
) -> tuple[int, dict[str, Any]]:
    """Validate, deduplicate, and admit a POST /v1/jobs submission against `store`.

    Checks idempotency by `spec.id` before config-dependent validation so retries after a
    config change (such as lowering maxTimeoutSec) still return 200 with the existing job.
    """
    ts = utc_now(now)
    state = snapshot_dict_state(store, costs_root=costs_root, now=ts)

    existing = find_existing_job(store, spec)
    if existing is not None:
        return 200, build_job_response(existing, state, ts)

    ok, status, err_code, msg, norm = validate_spec(
        spec, state["config"], deployed_gpu_type=deployed_gpu_type
    )
    if not ok or norm is None:
        return status, error_envelope(err_code, msg)

    ok, status, err_code, msg = check_admission(state, norm, ts)
    if not ok:
        return status, error_envelope(err_code, msg)

    rec = new_job_record(norm, ts)
    store[job_entry_key(norm["id"])] = rec
    return 201, {"id": norm["id"], "state": "queued"}
