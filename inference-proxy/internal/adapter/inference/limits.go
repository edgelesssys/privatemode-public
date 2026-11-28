package inference

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/edgelesssys/continuum/internal/oss/persist"
	"github.com/tidwall/gjson"
)

// vLLM's Model Runner V2 checks these counts only in the engine loop, where a request over a limit
// stops the engine for every request until the process restarts. Its frontend checks none of these
// totals. The caps are MAX_NUM_* in vllm/v1/worker/gpu/sample/logit_bias.py and
// VLLM_MAX_BAD_WORDS_TOTAL_TOKENS in bad_words.py. The fork adds these checks to vLLM's input
// processor with the 0.34 upgrade: drop this validator then. vLLM's Anthropic endpoint passes none
// of these fields, so only the OpenAI endpoints need it.
const (
	maxLogitBiasEntries = 1024
	maxAllowedTokenIDs  = 1024
	// vLLM allows 128 stop tokens, the model's own included, and checks them only on requests with
	// min_tokens. The bound leaves room for the model's own.
	maxStopTokenIDs = 100
	// maxBadWordsTokens bounds the tokens of all bad_words together. vLLM tokenizes each word with
	// and without a leading space. A byte-level BPE token covers at least one byte, so a word of n
	// bytes counts as 2n+1 tokens at most.
	maxBadWordsTokens = 1024
)

var errTooManyEntries = errors.New("too many entries")

// EngineLimitValidator is a [forwarder.RequestMutator] that rejects generation requests whose
// token lists exceed vLLM's engine limits. Run it after [mutators.StrictJSONValidator].
func EngineLimitValidator(r *http.Request) error {
	body, err := persist.ReadBodyUnlimited(r)
	if err != nil {
		return fmt.Errorf("reading request body: %w", err)
	}
	if err := checkEngineLimits(string(body)); err != nil {
		return forwarder.NewError("validating request", err, http.StatusBadRequest)
	}
	return nil
}

func checkEngineLimits(body string) error {
	type limit struct {
		field string
		max   int
	}
	limits := []limit{
		{"logit_bias", maxLogitBiasEntries},
		{"allowed_token_ids", maxAllowedTokenIDs},
	}
	if minTokensSet(gjson.Get(body, "min_tokens")) {
		limits = append(limits, limit{"stop_token_ids", maxStopTokenIDs})
	}
	for _, l := range limits {
		v := gjson.Get(body, l.field)
		n := 0
		switch {
		case v.IsObject():
			n = len(v.Map())
		case v.IsArray():
			n = len(v.Array())
		}
		if n > l.max {
			return fmt.Errorf("%s: %w, at most %d", l.field, errTooManyEntries, l.max)
		}
	}
	tokens := 0
	for _, word := range gjson.Get(body, "bad_words").Array() {
		tokens += 2*len(word.String()) + 1
	}
	if tokens > maxBadWordsTokens {
		return fmt.Errorf("bad_words: %w, at most %d tokens, counted as 2 per byte plus 1 per word", errTooManyEntries, maxBadWordsTokens)
	}
	return nil
}

// minTokensSet reports whether vLLM may read min_tokens as above 0. Only a JSON number up to 0,
// null or false is surely 0: pydantic reads strings like " 1_0" as numbers.
func minTokensSet(v gjson.Result) bool {
	switch v.Type {
	case gjson.Null, gjson.False:
		return false
	case gjson.Number:
		return v.Float() > 0
	default:
		return v.Exists()
	}
}
