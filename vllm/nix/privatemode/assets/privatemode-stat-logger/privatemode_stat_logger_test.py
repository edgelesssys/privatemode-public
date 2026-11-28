# Unit tests for privatemode_stat_logger.py
# No vLLM installed: vLLM types are replaced by doubles generated from the plugin's
# REQUIRED_VLLM_FIELDS declaration.
#
# The worker shares the caller's event loop, so tests that drive it are coroutines and
# must await for it to run at all. The collector serves from its own thread, so
# blocking it does not block the loop.

from __future__ import annotations

import asyncio
import dataclasses
import json
import os
import threading
import time
from collections import deque
from collections.abc import Callable
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import privatemode_stat_logger as psl
import pytest
from prometheus_client import REGISTRY

# Generous: bounds a hang
_WAIT_SECONDS = 10.0
_POLL_SECONDS = 0.005


def _double(type_name: str) -> type:
    """Dataclass with exactly the fields the plugin declares for the type."""
    fields = dict(psl.REQUIRED_VLLM_FIELDS)[type_name]
    return dataclasses.make_dataclass(type_name, list(fields))


_VllmConfig = _double("VllmConfig")
_ParallelConfig = _double("ParallelConfig")
_SchedulerStats = _double("SchedulerStats")
_IterationStats = _double("IterationStats")
_FinishedRequestStats = _double("FinishedRequestStats")


class _FinishReason:
    """Stub for vLLM's enum, which the plugin is expected to stringify."""

    def __str__(self) -> str:
        return "length"


def _vllm_config(frontend_index: int) -> object:
    parallel = _ParallelConfig(_api_process_rank=frontend_index)
    return _VllmConfig(parallel_config=parallel)


def _finished(request_id: str = "req-1") -> object:
    return _FinishedRequestStats(
        request_id=request_id,
        finish_reason=_FinishReason(),
        num_prompt_tokens=11,
        num_generation_tokens=22,
        num_cached_tokens=3,
        max_tokens_param=16,
        queued_time=0.125,
        prefill_time=0.25,
        decode_time=0.5,
        e2e_latency=1.25,
    )


def _metric(name: str, frontend_index: int = 3, **labels: str) -> float:
    labels["frontend_index"] = str(frontend_index)
    value = REGISTRY.get_sample_value(name, labels)
    return 0.0 if value is None else value


async def _stop_worker(logger: psl.PrivatemodeStatLogger) -> None:
    """Cancels the worker and waits for it to end, as loop shutdown does.

    `asyncio.wait` reports the outcome instead of re-raising it, so the worker's
    cancellation -- its normal ending -- is observed rather than suppressed.
    """
    worker = logger._worker
    if worker is None:
        return
    worker.cancel()
    done, _ = await asyncio.wait({worker}, timeout=_WAIT_SECONDS)
    assert done, "the worker did not end"


async def _await(predicate: Callable[[], bool], message: str) -> None:
    """Yields to the loop until `predicate` holds, giving the worker a chance to run."""
    deadline = time.monotonic() + _WAIT_SECONDS
    while not predicate():
        assert time.monotonic() < deadline, message
        await asyncio.sleep(_POLL_SECONDS)


async def _await_metric(name: str, minimum: float, **labels: str) -> None:
    await _await(
        lambda: _metric(name, **labels) >= minimum, f"{name} stayed below {minimum}"
    )


class _Collector:
    """Loopback HTTP collector recording decoded request bodies.

    `statuses` is consumed one response at a time; 200 once exhausted.
    """

    def __init__(self) -> None:
        self.statuses: deque[int] = deque()
        # Set to hold every response, which parks the worker inside its POST.
        self.gate: threading.Event | None = None
        self.bodies: list[dict] = []
        self._lock = threading.Lock()
        collector = self

        class _Handler(BaseHTTPRequestHandler):
            def do_POST(self) -> None:  # noqa: N802
                body = self.rfile.read(int(self.headers["Content-Length"]))
                # Mirror `httprpc` server behaviour for wrong content type
                content_type = self.headers.get("Content-Type", "")
                if not content_type.startswith("application/json"):
                    self.send_response(415)
                    self.end_headers()
                    return
                status = collector.statuses.popleft() if collector.statuses else 200
                with collector._lock:
                    collector.bodies.append(json.loads(body))
                if collector.gate is not None:
                    collector.gate.wait(_WAIT_SECONDS)
                self.send_response(status)
                self.end_headers()

            def log_message(self, *args: object, **kwargs: object) -> None:
                pass

        self._server = ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
        self.url = f"http://127.0.0.1:{self._server.server_port}/SubmitStatsEvents"
        # Short poll interval: it also bounds how long `close()` takes.
        threading.Thread(
            target=self._server.serve_forever, args=(0.02,), daemon=True
        ).start()

    def count(self) -> int:
        with self._lock:
            return len(self.bodies)

    async def wait_for(self, count: int) -> list[dict]:
        await _await(
            lambda: self.count() >= count,
            f"expected {count} POSTs, got {self.count()}",
        )
        with self._lock:
            return list(self.bodies)

    def close(self) -> None:
        self._server.shutdown()
        self._server.server_close()


@pytest.fixture
def collector():
    collector = _Collector()
    yield collector
    collector.close()


@pytest.fixture
async def start_logger(collector, monkeypatch):
    """Builds loggers against `collector` and tears their workers down."""
    started: list[psl.PrivatemodeStatLogger] = []

    def start(
        frontend_index: int = 3,
        timeout: str = "1.0",
        batch_size: str = "1000",
        buffer_size: str = "8192",
    ) -> psl.PrivatemodeStatLogger:
        monkeypatch.setenv(psl.ENV_URL, collector.url)
        monkeypatch.setenv(psl.ENV_TIMEOUT_SECONDS, timeout)
        monkeypatch.setenv(psl.ENV_BATCH_SIZE, batch_size)
        monkeypatch.setenv(psl.ENV_BUFFER_SIZE, buffer_size)
        logger = psl.PrivatemodeStatLogger(_vllm_config(frontend_index), [0])
        started.append(logger)
        return logger

    yield start

    for logger in started:
        await _stop_worker(logger)


async def test_queue_state_event(collector, start_logger):
    logger = start_logger(frontend_index=3)

    logger.record(
        _SchedulerStats(
            num_waiting_reqs=7,
            num_skipped_waiting_reqs=2,
            num_running_reqs=5,
            kv_cache_usage=0.25,
        ),
        None,
    )

    assert (await collector.wait_for(1))[0] == {
        "frontend_index": 3,
        "pid": os.getpid(),
        "events": [
            {
                "type": "queue_state",
                "num_waiting_capacity": 7,
                "num_waiting_deferred": 2,
                "num_running": 5,
                "kv_cache_usage": 0.25,
            }
        ],
    }


async def test_request_finished_event(collector, start_logger):
    logger = start_logger()

    logger.record(None, _IterationStats(finished_requests=[_finished()]))

    (body,) = await collector.wait_for(1)
    (event,) = body["events"]
    del event["event_id"]  # a fresh uuid4 per event
    assert body == {
        "frontend_index": 3,
        "pid": os.getpid(),
        "events": [
            {
                "type": "request_finished",
                "request_id": "req-1",
                "finish_reason": "length",
                "num_prompt_tokens": 11,
                "num_generation_tokens": 22,
                "num_cached_tokens": 3,
                "max_tokens": 16,
                "queued_time_engine_seconds": 0.125,
                "prefill_time_engine_seconds": 0.25,
                "decode_time_engine_seconds": 0.5,
                "e2e_latency_frontend_seconds": 1.25,
            }
        ],
    }


async def _park_worker_in_post(collector, logger) -> None:
    """Records one event and holds its POST open, so the buffer is observably static."""
    collector.gate = threading.Event()
    logger.record(None, _IterationStats(finished_requests=[_finished("primer")]))
    await collector.wait_for(1)


async def test_events_are_posted_in_batches_of_at_most_batch_size(
    collector, start_logger
):
    logger = start_logger(batch_size="2")
    # Parks the worker mid-POST, so the five events below are all buffered.
    await _park_worker_in_post(collector, logger)
    count = "privatemode_stat_logger_batch_events_count"
    total = "privatemode_stat_logger_batch_events_sum"
    before = {name: _metric(name) for name in (count, total)}
    ids = [f"req-{i}" for i in range(5)]

    logger.record(None, _IterationStats(finished_requests=[_finished(i) for i in ids]))
    collector.gate.set()

    batches = (await collector.wait_for(4))[1:]
    assert [len(body["events"]) for body in batches] == [2, 2, 1]
    assert [e["request_id"] for body in batches for e in body["events"]] == ids

    await _await_metric(count, before[count] + 3)
    assert _metric(total) == before[total] + 5


async def test_full_buffer_drops_oldest_events(collector, start_logger):
    logger = start_logger(buffer_size="2")
    await _park_worker_in_post(collector, logger)
    dropped_before = _metric("privatemode_stat_logger_dropped_events_total")

    logger.record(
        None,
        _IterationStats(finished_requests=[_finished(f"req-{i}") for i in range(3)]),
    )
    collector.gate.set()

    surviving = (await collector.wait_for(2))[1]["events"]
    assert [e["request_id"] for e in surviving] == ["req-1", "req-2"]
    assert _metric("privatemode_stat_logger_dropped_events_total") == dropped_before + 1


async def test_failed_post_is_retried_once_then_discarded(
    collector, start_logger, monkeypatch
):
    monkeypatch.setattr(psl, "_BACKOFF_SECONDS", 0.01)
    collector.statuses.extend([500, 500])
    logger = start_logger()
    posts = "privatemode_stat_logger_posts_total"
    discarded = "privatemode_stat_logger_discarded_events_total"
    failures_before = _metric(posts, outcome="failure")
    discarded_before = _metric(discarded)

    # Batch is discarded after two 500 responses
    logger.record(None, _IterationStats(finished_requests=[_finished("doomed")]))
    first, retry = await collector.wait_for(2)
    assert [e["request_id"] for e in first["events"]] == ["doomed"]
    assert retry["events"] == first["events"]

    # The next batch arrives
    logger.record(None, _IterationStats(finished_requests=[_finished("next")]))
    assert [e["request_id"] for e in (await collector.wait_for(3))[2]["events"]] == [
        "next"
    ]
    await _await_metric(posts, failures_before + 2, outcome="failure")
    assert _metric(discarded) == discarded_before + 1


async def test_failed_post_is_retried_and_the_retry_delivers(collector, start_logger):
    collector.statuses.append(500)
    logger = start_logger()
    posts = "privatemode_stat_logger_posts_total"
    failures_before = _metric(posts, outcome="failure")
    successes_before = _metric(posts, outcome="success")
    discarded_before = _metric("privatemode_stat_logger_discarded_events_total")

    # A single failure causes a retry, which succeeds
    logger.record(None, _IterationStats(finished_requests=[_finished("rescued")]))
    first, retry = await collector.wait_for(2)
    assert retry["events"] == first["events"]
    assert [e["request_id"] for e in retry["events"]] == ["rescued"]

    await _await_metric(posts, successes_before + 1, outcome="success")
    assert _metric(posts, outcome="failure") == failures_before + 1
    assert _metric("privatemode_stat_logger_discarded_events_total") == discarded_before


def _assert_degraded_loudly(logger, caplog, frontend_index: int = 3) -> None:
    """Asserts the plugin is off and said so once."""
    assert logger._enabled is False
    assert [r.levelname for r in caplog.records if r.exc_info] == ["ERROR"]
    assert (
        REGISTRY.get_sample_value(
            "privatemode_stat_logger_healthy", {"frontend_index": str(frontend_index)}
        )
        == 0
    )


async def test_record_never_raises_and_silences_the_feed(start_logger, caplog):
    class _Exploding:
        def __getattr__(self, name: str) -> object:
            raise RuntimeError(f"attribute {name} unavailable")

    logger = start_logger()

    logger.record(_Exploding(), None)

    _assert_degraded_loudly(logger, caplog)

    logger.record(_Exploding(), None)
    # Silenced, not merely reported: the second call neither logs nor buffers.
    _assert_degraded_loudly(logger, caplog)
    assert logger._queue.empty()


async def test_worker_mid_post_is_stopped_by_shutdown(collector, start_logger):
    logger = start_logger()
    await _park_worker_in_post(collector, logger)

    await _stop_worker(logger)
    collector.gate.set()  # releases the collector's parked handler thread

    assert logger._worker.done()
    assert logger._session.closed


async def test_record_after_shutdown_does_not_raise(collector, start_logger):
    logger = start_logger()
    await _stop_worker(logger)

    # Queues into a queue nobody drains any more: the best-effort contract.
    logger.record(None, _IterationStats(finished_requests=[_finished()]))

    assert logger._enabled is True


@pytest.mark.parametrize(
    "setting,value",
    [
        ("timeout", "0"),
        ("batch_size", "0"),
    ],
)
async def test_invalid_configuration_degrades_loudly(
    start_logger, caplog, setting, value
):
    logger = start_logger(**{setting: value})

    _assert_degraded_loudly(logger, caplog)
    assert logger._worker is None


async def test_missing_url_degrades_loudly(monkeypatch, caplog):
    monkeypatch.delenv(psl.ENV_URL, raising=False)

    logger = psl.PrivatemodeStatLogger(_vllm_config(4), [0])

    _assert_degraded_loudly(logger, caplog, frontend_index=4)
    assert logger._worker is None


async def test_unreadable_frontend_index_degrades_loudly(caplog):
    class _NoParallelConfig:
        @property
        def parallel_config(self) -> object:
            raise AttributeError("parallel_config")

    logger = psl.PrivatemodeStatLogger(_NoParallelConfig(), [0])

    _assert_degraded_loudly(logger, caplog, frontend_index=-1)
    assert logger._worker is None


def test_construction_off_the_event_loop_degrades_loudly(
    collector, monkeypatch, caplog
):
    monkeypatch.setenv(psl.ENV_URL, collector.url)

    logger = psl.PrivatemodeStatLogger(_vllm_config(5), [0])

    _assert_degraded_loudly(logger, caplog, frontend_index=5)
    assert logger._worker is None
