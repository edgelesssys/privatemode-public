package adapter_test

import (
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEngineLimits(t *testing.T) {
	salt := `"cache_salt":"` + strings.Repeat("a", 32) + `"`
	var biases, ids []string
	for i := range 1025 {
		biases = append(biases, `"`+strconv.Itoa(i)+`":-1`)
		ids = append(ids, strconv.Itoa(i))
	}
	manyBiases := "{" + strings.Join(biases, ",") + "}"
	manyIDs := "[" + strings.Join(ids, ",") + "]"
	testCases := map[string]struct {
		endpoint   string
		body       string
		wantStatus int
	}{
		"chat rejects too many logit_bias entries": {
			endpoint: constants.OpenAIChatCompletionsEndpoint,
			body:     `{"logit_bias":` + manyBiases + `,` + salt + `}`, wantStatus: http.StatusBadRequest,
		},
		"legacy completions reject too many allowed_token_ids": {
			endpoint: constants.OpenAILegacyCompletionsEndpoint,
			body:     `{"allowed_token_ids":` + manyIDs + `,` + salt + `}`, wantStatus: http.StatusBadRequest,
		},
		"legacy completions reject too many stop_token_ids with min_tokens": {
			endpoint: constants.OpenAILegacyCompletionsEndpoint,
			body:     `{"stop_token_ids":` + manyIDs + `,"min_tokens":1,` + salt + `}`, wantStatus: http.StatusBadRequest,
		},
		"messages forward fields vLLM's Anthropic endpoint ignores": {
			endpoint: constants.AnthropicMessagesEndpoint,
			body:     `{"logit_bias":` + manyBiases + `,"max_tokens":100,` + salt + `}`, wantStatus: http.StatusOK,
		},
		"chat forwards lists within the limits": {
			endpoint: constants.OpenAIChatCompletionsEndpoint,
			body:     `{"logit_bias":{"1":-1},"stop_token_ids":` + manyIDs + `,` + salt + `}`, wantStatus: http.StatusOK,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			w, _, upstreamBodies := serve(t, tc.endpoint, tc.body, nil)

			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			if tc.wantStatus != http.StatusOK {
				assert.Empty(t, upstreamBodies, "rejected requests must not reach the workload")
				return
			}
			assert.Len(t, upstreamBodies, 1)
		})
	}
}
