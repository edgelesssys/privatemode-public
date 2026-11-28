# Copyright Edgeless Systems GmbH.
# Copyright contributors to the vLLM project.
#
# Based on Apache-2.0 licensed code from vLLM.
# Modifications by Edgeless Systems GmbH are proprietary.
# See LICENSE and vllm/LICENSE.upstream

from vllm.config.watermarking import WatermarkConfig
from vllm.tokenizers import TokenizerLike


def _find_prefix(token_ids: list[int], prefix: list[int], start: int) -> int:
    """Return the index of the first `prefix` at or after `start`, or -1."""
    while True:
        try:
            start = token_ids.index(prefix[0], start)
        except ValueError:
            return -1
        if token_ids[start : start + len(prefix)] == prefix:
            return start
        start += 1


def _rfind_prefixes(token_ids: list[int], prefixes: list[list[int]]) -> tuple[int, int]:
    """Return the start and end of the last of any of `prefixes`, or (-1, 0).

    Searches a reversed copy with `list.index`. Reversing and searching both
    run in C, whereas a Python loop over the tokens from the end is about
    twice as slow when the last turn is long or the prompt has no prefixes.
    The search stops at the last turn, so long conversations stay cheap.
    """
    reversed_ids = token_ids[::-1]
    num_tokens = len(token_ids)
    best = (-1, 0)
    for prefix in prefixes:
        # Search only the tokens after the best match so far, so a prefix that
        # does not occur in the last turn does not scan the whole conversation.
        stop = num_tokens - 1 - best[0] if best[0] >= 0 else num_tokens
        i = 0
        while True:
            try:
                i = reversed_ids.index(prefix[0], i, stop)
            except ValueError:
                break
            start = num_tokens - 1 - i
            if token_ids[start : start + len(prefix)] == prefix:
                best = (start, start + len(prefix))
                break
            i += 1
    return best


def count_answer_tokens(
    prompt_token_ids: list[int],
    reset_prefixes: list[list[int]],
    assistant_prefix: list[int],
) -> int:
    """Count the prefill tokens that belong to the answer being generated.

    A reset prefix (a user message or a tool result) starts a new turn. The
    answer tokens are the tokens after the first assistant prefix that follows
    the last reset prefix. Without such an assistant prefix the count starts at
    the reset prefix. Without a reset prefix the count starts after the first
    assistant prefix, and a prefill without any prefix counts in full.
    """
    num_tokens = len(prompt_token_ids)
    reset_start, reset_end = _rfind_prefixes(prompt_token_ids, reset_prefixes)
    assistant_start = _find_prefix(prompt_token_ids, assistant_prefix, reset_end)
    if assistant_start >= 0:
        return num_tokens - assistant_start - len(assistant_prefix)
    if reset_start >= 0:
        return num_tokens - reset_start
    return num_tokens


def _encode_prefix(tokenizer: TokenizerLike, name: str, text: str) -> list[int]:
    token_ids = list(tokenizer.encode(text, add_special_tokens=False))
    if not token_ids:
        raise ValueError(f"watermark_config.{name} tokenizes to no tokens")
    return token_ids


class WatermarkDelay:
    """Number of tokens at the start of an answer that are sampled without the
    watermark, given the turn prefixes of the model's chat template."""

    def __init__(self, config: WatermarkConfig, tokenizer: TokenizerLike) -> None:
        assert (
            config.user_turn_prefix
            and config.assistant_turn_prefix
            and config.tool_result_turn_prefix
        )
        prefixes = {
            name: _encode_prefix(tokenizer, name, text)
            for name, text in (
                ("user_turn_prefix", config.user_turn_prefix),
                ("assistant_turn_prefix", config.assistant_turn_prefix),
                ("tool_result_turn_prefix", config.tool_result_turn_prefix),
            )
        }
        self.reset_prefixes = [
            prefixes["user_turn_prefix"],
            prefixes["tool_result_turn_prefix"],
        ]
        self.assistant_prefix = prefixes["assistant_turn_prefix"]
        self.delay_tokens = config.delay_tokens

    def remaining_tokens(self, prompt_token_ids: list[int] | None) -> int:
        """Return by how many tokens the watermarking should be delayed."""
        if prompt_token_ids is None:
            return 0
        answer_tokens = count_answer_tokens(
            prompt_token_ids, self.reset_prefixes, self.assistant_prefix
        )
        return max(0, self.delay_tokens - answer_tokens)
