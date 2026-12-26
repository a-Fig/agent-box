"""Dated Modal pricing constants for runner-v1 cost estimation.

Sourced from https://modal.com/pricing on 2026-11-27.
Keep this module stdlib-only (no modal import) so unit tests run anywhere.
"""

# Standard 1x Modal Function compute rates (USD per second).
# Modal bills CPU by the core; one busy CPU in a container is billed as at least one (core.CPU_USE_FACTOR).
CPU_CORE_SEC_USD = 0.0000131
MEM_GIB_SEC_USD = 0.00000222

# Non-preemptible Modal Sandbox compute multiplier (3x CPU and memory).
# Published Sandbox rates on 2026-11-27 are ~$0.00003942/core-s and ~$0.00000667/GiB-s.
SANDBOX_CPU_MEM_MULTIPLIER = 3.0

# The GPU a gpu job runs on, and its rate (USD per second, 1x in both Function and Sandbox modes).
GPU_TYPE = "T4"
GPU_SEC_USD = 0.000164
