"""Stubs for vLLM, which the unit tests run without.

conftest.py is imported ahead of the test modules beside it, which makes it suitable
to manipulate `sys.modules` before `privatemode_stat_logger` is first imported.
"""

from __future__ import annotations

import sys
import types


class AggregateStatLoggerBase:
    """Placeholder for `vllm.v1.metrics.loggers.AggregateStatLoggerBase`."""


def _install_stat_logger_base_stub() -> None:
    for name in ("vllm", "vllm.v1", "vllm.v1.metrics"):
        sys.modules.setdefault(name, types.ModuleType(name))

    loggers = types.ModuleType("vllm.v1.metrics.loggers")
    loggers.AggregateStatLoggerBase = AggregateStatLoggerBase  # type: ignore[attr-defined]
    sys.modules["vllm.v1.metrics.loggers"] = loggers


_install_stat_logger_base_stub()
