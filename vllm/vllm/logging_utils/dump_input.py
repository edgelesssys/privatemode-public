# Copyright Edgeless Systems GmbH.
# Copyright contributors to the vLLM project.
#
# Based on Apache-2.0 licensed code from vLLM.
# Modifications by Edgeless Systems GmbH are proprietary.
# See LICENSE and vllm/LICENSE.upstream

import contextlib
import enum

import torch

from vllm.config import VllmConfig
from vllm.logger import init_logger
from vllm.logging_utils.anonymize import tensor_repr_no_data
from vllm.v1.core.sched.output import SchedulerOutput
from vllm.v1.metrics.stats import SchedulerStats
from vllm.version import __version__ as VLLM_VERSION

logger = init_logger(__name__)


def prepare_object_to_dump(obj) -> str:
    # Fail closed: raw strings and numbers may be prompt text or token IDs.
    if isinstance(obj, str):
        return f"str(len={len(obj)})"
    elif isinstance(obj, dict):
        dict_str = ", ".join(
            [
                f"{prepare_object_to_dump(k)}: {prepare_object_to_dump(v)}"
                for k, v in obj.items()
            ]
        )
        return f"{{{dict_str}}}"
    elif isinstance(obj, list):
        return f"[{', '.join([prepare_object_to_dump(v) for v in obj])}]"
    elif isinstance(obj, set):
        return f"[{', '.join([prepare_object_to_dump(v) for v in list(obj)])}]"
        # return [prepare_object_to_dump(v) for v in list(obj)]
    elif isinstance(obj, tuple):
        return f"[{', '.join([prepare_object_to_dump(v) for v in obj])}]"
    elif isinstance(obj, enum.Enum):
        return repr(obj)
    elif isinstance(obj, torch.Tensor):
        # We only print the 'draft' of the tensor to not expose sensitive data
        # and to get some metadata in case of CUDA runtime crashed
        return tensor_repr_no_data(obj)
    elif hasattr(obj, "anon_repr"):
        return obj.anon_repr()
    elif obj is None or isinstance(obj, bool):
        return repr(obj)
    else:
        # Fail closed: types without `anon_repr` may carry request content.
        return f"{type(obj).__name__}(...)"


def dump_engine_exception(
    config: VllmConfig,
    scheduler_output: SchedulerOutput,
    scheduler_stats: SchedulerStats | None,
):
    # NOTE: ensure we can log extra info without risking raises
    # unexpected errors during logging
    with contextlib.suppress(Exception):
        _dump_engine_exception(config, scheduler_output, scheduler_stats)


def _dump_engine_exception(
    config: VllmConfig,
    scheduler_output: SchedulerOutput,
    scheduler_stats: SchedulerStats | None,
):
    logger.error(
        "Dumping input data for V1 LLM engine (v%s) with config: %s, ",
        VLLM_VERSION,
        config,
    )
    try:
        dump_obj = prepare_object_to_dump(scheduler_output)
        logger.error("Dumping scheduler output for model execution: %s", dump_obj)
        if scheduler_stats:
            logger.error("Dumping scheduler stats: %s", scheduler_stats)
    except Exception:
        logger.exception("Error preparing object to dump")
