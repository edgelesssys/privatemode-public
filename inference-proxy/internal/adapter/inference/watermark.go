package inference

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/edgelesssys/continuum/internal/oss/persist"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	// minWatermarkTemperature is the lowest temperature a watermarked request is sampled with.
	// Temperature 0 is greedy sampling, which carries no watermark.
	minWatermarkTemperature = 0.2
	// minWatermarkTopK is the lowest top_k above 0 a watermarked request is sampled with.
	// top_k 1 is greedy sampling. 0 and -1 disable top_k.
	minWatermarkTopK = 20
	// minWatermarkTopP is the lowest top_p a watermarked request is sampled with. A small top_p
	// keeps only the most likely token wherever that token has more than top_p of the mass. 0.95
	// is the GLM models' default (GLM-5.3's override in values.yaml, GLM-5.3-Flash's generation
	// config), the setting the watermark was measured at.
	minWatermarkTopP = 0.95
	// maxWatermarkMinP is the highest min_p a watermarked request is sampled with. A high min_p
	// drops every token much less likely than the most likely one. 0.15 is the GLM models' default
	// (values.yaml), so the bound never changes a GLM request that keeps the default.
	maxWatermarkMinP = 0.15
	// maxWatermarkLogitShift is the highest logit_bias a watermarked request is sampled with, in
	// logits after the temperature. vLLM divides the bias by the temperature, so the cap is
	// maxWatermarkLogitShift times the request's temperature, at most maxWatermarkLogitShift. A
	// large positive bias forces its token. A shift of 1 favors a token at most e (2.7) times.
	// Negative biases only ban tokens and stay.
	maxWatermarkLogitShift = 1.0
)

var (
	errWatermarkingDisabled = errors.New("watermarking cannot be disabled")
	errDeprecatedField      = errors.New("not supported on watermarked models")
	errNotANumber           = errors.New("must be a number")
)

// deprecatedFields bypass or weaken the watermark, or report log probabilities of alternative
// tokens, which come from the distribution before the watermark and show the greedy token at
// each position. They are forwarded until v1.66 of the inference-proxy and rejected from then
// on. On legacy completions, logprobs is the number of alternatives and is deprecated too. On
// chat completions it only asks for the sampled token's log probability and stays allowed.
var deprecatedFields = []string{
	"use_beam_search", "bad_words", "allowed_token_ids",
	"top_logprobs", "logprob_token_ids", "prompt_logprobs",
}

// WatermarkEnforcer is a [forwarder.RequestMutator] that keeps generation requests watermarked:
// it rejects requests that opt out of vLLM's watermark and moves the sampling parameters into the
// bounds above. Requests for at most one output token keep their sampling parameters, since the
// watermark needs far more tokens to be detected. Run it after [mutators.StrictJSONValidator].
func (a *Adapter) WatermarkEnforcer(r *http.Request) error {
	if !a.EnforceWatermarking {
		return nil
	}
	body, err := persist.ReadBodyUnlimited(r)
	if err != nil {
		return fmt.Errorf("reading request body: %w", err)
	}
	mutated, deprecated, err := enforceWatermark(string(body), r.URL.Path, a.RejectDeprecatedWatermarkFields)
	if err != nil {
		return err
	}
	if len(deprecated) > 0 {
		a.Log.InfoContext(r.Context(), "Forwarding deprecated fields that weaken the watermark", "fields", deprecated)
	}
	if mutated != string(body) {
		a.Log.DebugContext(r.Context(), "Moved sampling parameters into the watermark bounds")
		persist.SetBody(r, []byte(mutated))
	}
	return nil
}

// enforceWatermark applies the watermark rules to a request body sent to endpoint.
// rejectDeprecated rejects requests that set [deprecatedFields]. Otherwise they are forwarded
// and returned.
func enforceWatermark(body, endpoint string, rejectDeprecated bool) (string, []string, error) {
	// On chat completions, vLLM prefers max_completion_tokens over max_tokens.
	chat := endpoint == constants.OpenAIChatCompletionsEndpoint
	// vLLM coerces strings and numbers to bool, so only the values that keep the watermark pass.
	if v := gjson.Get(body, "watermarking"); v.Exists() && v.Type != gjson.Null && v.Type != gjson.True {
		return "", nil, forwarder.NewError("validating request", errWatermarkingDisabled, http.StatusBadRequest)
	}

	single := singleToken(body, chat)
	deprecated := deprecatedSet(body, endpoint, single)
	if rejectDeprecated && len(deprecated) > 0 {
		err := fmt.Errorf("%s: %w", strings.Join(deprecated, ", "), errDeprecatedField)
		return "", nil, forwarder.NewError("validating request", err, http.StatusBadRequest)
	}
	if single {
		return body, deprecated, nil
	}

	if err := checkNumbers(body); err != nil {
		return "", nil, forwarder.NewError("validating request", err, http.StatusBadRequest)
	}
	var err error
	if v, ok := number(gjson.Get(body, "temperature")); ok && !(v >= minWatermarkTemperature) {
		if body, err = sjson.Set(body, "temperature", minWatermarkTemperature); err != nil {
			return "", nil, fmt.Errorf("setting temperature: %w", err)
		}
	}
	if v, ok := number(gjson.Get(body, "top_k")); ok && v >= 1 && v < minWatermarkTopK {
		if body, err = sjson.Set(body, "top_k", minWatermarkTopK); err != nil {
			return "", nil, fmt.Errorf("setting top_k: %w", err)
		}
	}
	if v, ok := number(gjson.Get(body, "top_p")); ok && !(v >= minWatermarkTopP) {
		if body, err = sjson.Set(body, "top_p", minWatermarkTopP); err != nil {
			return "", nil, fmt.Errorf("setting top_p: %w", err)
		}
	}
	if v, ok := number(gjson.Get(body, "min_p")); ok && !(v <= maxWatermarkMinP) {
		if body, err = sjson.Set(body, "min_p", maxWatermarkMinP); err != nil {
			return "", nil, fmt.Errorf("setting min_p: %w", err)
		}
	}
	// Without a temperature, the watermarked models sample at 1: GLM-5.3's override in values.yaml,
	// GLM-5.3-Flash's generation config and vLLM's default for gpt-oss.
	temperature := 1.0
	if v, ok := number(gjson.Get(body, "temperature")); ok && v < temperature {
		temperature = v
	}
	if body, err = capLogitBias(body, maxWatermarkLogitShift*temperature); err != nil {
		return "", nil, err
	}
	return body, deprecated, nil
}

// checkNumbers rejects bounded fields that are not numbers. They could not be bounded:
// pydantic reads some strings ParseFloat rejects, like "0__1" as 1.
func checkNumbers(body string) error {
	for _, field := range []string{"temperature", "top_k", "top_p", "min_p"} {
		if v, ok := number(gjson.Get(body, field)); ok && math.IsNaN(v) {
			return fmt.Errorf("%s: %w", field, errNotANumber)
		}
	}
	var err error
	gjson.Get(body, "logit_bias").ForEach(func(_, value gjson.Result) bool {
		if v, ok := number(value); ok && math.IsNaN(v) {
			err = fmt.Errorf("logit_bias: %w", errNotANumber)
		}
		return err == nil
	})
	return err
}

// capLogitBias lowers every logit_bias value above limit to it.
func capLogitBias(body string, limit float64) (string, error) {
	biases := gjson.Get(body, "logit_bias")
	if !biases.IsObject() {
		return body, nil
	}
	var b strings.Builder
	capped := false
	b.WriteByte('{')
	biases.ForEach(func(key, value gjson.Result) bool {
		if b.Len() > 1 {
			b.WriteByte(',')
		}
		b.WriteString(key.Raw)
		b.WriteByte(':')
		if v, ok := number(value); ok && !(v <= limit) {
			b.WriteString(strconv.FormatFloat(limit, 'g', -1, 64))
			capped = true
		} else {
			b.WriteString(value.Raw)
		}
		return true
	})
	b.WriteByte('}')
	if !capped {
		return body, nil
	}
	body, err := sjson.SetRaw(body, "logit_bias", b.String())
	if err != nil {
		return "", fmt.Errorf("setting logit_bias: %w", err)
	}
	return body, nil
}

// deprecatedSet returns the deprecated fields the request sets. Requests for at most one output
// token may set them, except for prompt log probabilities: they show the most likely token at
// every prompt position, so one request rebuilds the greedy answer to a prompt. vLLM asks for
// them with prompt_logprobs, or with echo and the number of alternatives. logprobs is that number
// only on legacy completions. Anthropic messages have neither field.
func deprecatedSet(body, endpoint string, single bool) []string {
	legacy := endpoint == constants.OpenAILegacyCompletionsEndpoint
	alternatives := "top_logprobs"
	if legacy {
		alternatives = "logprobs"
	}
	if single {
		if set := setFields(body, []string{"prompt_logprobs"}); len(set) > 0 {
			return set
		}
		if len(setFields(body, []string{"echo"})) == 0 {
			return nil
		}
		if set := setFields(body, []string{alternatives}); len(set) > 0 {
			return append([]string{"echo"}, set...)
		}
		return nil
	}
	set := setFields(body, deprecatedFields)
	if legacy {
		set = append(set, setFields(body, []string{"logprobs"})...)
	}
	return set
}

// setFields returns the fields the request sets. Absent, null, false, 0, empty arrays and empty
// objects count as unset. Other strings and numbers count as set, even strings vLLM reads as
// false, so only unambiguous empty values pass. A log probability count of 0 asks for no
// alternatives.
func setFields(body string, fields []string) []string {
	var set []string
	for _, field := range fields {
		v := gjson.Get(body, field)
		switch {
		case !v.Exists(), v.Type == gjson.Null, v.Type == gjson.False, v.Type == gjson.Number && v.Float() == 0:
		case v.IsArray() && len(v.Array()) == 0, v.IsObject() && len(v.Map()) == 0:
		default:
			set = append(set, field)
		}
	}
	return set
}

// singleToken reports whether the request allows at most one output token. Absent or null
// limits allow more.
func singleToken(body string, chat bool) bool {
	limit := gjson.Get(body, "max_tokens")
	if chat {
		if v := gjson.Get(body, "max_completion_tokens"); v.Exists() && v.Type != gjson.Null {
			limit = v
		}
	}
	v, ok := number(limit)
	return ok && v <= 1
}

// number returns a JSON number, numeric string or bool as vLLM's request validation reads it
// (pydantic coerces false to 0 and true to 1). A string that does not parse as a float returns
// NaN.
func number(v gjson.Result) (float64, bool) {
	switch v.Type {
	case gjson.False:
		return 0, true
	case gjson.True:
		return 1, true
	case gjson.Number:
		return v.Float(), true
	case gjson.String:
		f, err := strconv.ParseFloat(strings.TrimSpace(v.Str), 64)
		if err != nil {
			return math.NaN(), true
		}
		return f, true
	default:
		return 0, false
	}
}
