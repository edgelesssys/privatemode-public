package inference

import (
	"errors"
	"net/http"
	"testing"

	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnforceWatermark(t *testing.T) {
	testCases := map[string]struct {
		body string
		chat bool
		// messages selects /v1/messages instead of legacy completions.
		messages bool
		// beforeV166 forwards deprecated fields instead of rejecting them.
		beforeV166     bool
		wantDeprecated []string
		want           string
		wantErr        error
	}{
		"no sampling fields":                        {body: `{"model":"m"}`, want: `{"model":"m"}`},
		"watermarking true":                         {body: `{"watermarking":true}`, want: `{"watermarking":true}`},
		"watermarking null":                         {body: `{"watermarking":null}`, want: `{"watermarking":null}`},
		"watermarking false":                        {body: `{"watermarking":false}`, wantErr: errWatermarkingDisabled},
		"watermarking false string":                 {body: `{"watermarking":"false"}`, wantErr: errWatermarkingDisabled},
		"watermarking zero":                         {body: `{"watermarking":0}`, wantErr: errWatermarkingDisabled},
		"watermarking false on a single token":      {body: `{"watermarking":false,"max_tokens":1}`, wantErr: errWatermarkingDisabled},
		"beam search":                               {body: `{"use_beam_search":true}`, wantErr: errDeprecatedField},
		"beam search string":                        {body: `{"use_beam_search":"yes"}`, wantErr: errDeprecatedField},
		"beam search off":                           {body: `{"use_beam_search":false}`, want: `{"use_beam_search":false}`},
		"echo alone":                                {body: `{"echo":true}`, want: `{"echo":true}`},
		"logit_bias capped":                         {body: `{"logit_bias":{"1":100,"2":-100,"3":0.5,"4":"7","5":true}}`, want: `{"logit_bias":{"1":1,"2":-100,"3":0.5,"4":1,"5":true}}`},
		"logit_bias at the bound":                   {body: `{"logit_bias":{"1":1}}`, want: `{"logit_bias":{"1":1}}`},
		"logit_bias at temperature 0.5":             {body: `{"temperature":0.5,"logit_bias":{"1":1}}`, want: `{"temperature":0.5,"logit_bias":{"1":0.5}}`},
		"logit_bias at temperature 0":               {body: `{"temperature":0,"logit_bias":{"1":1}}`, want: `{"temperature":0.2,"logit_bias":{"1":0.2}}`},
		"logit_bias at temperature 2":               {body: `{"temperature":2,"logit_bias":{"1":5}}`, want: `{"temperature":2,"logit_bias":{"1":1}}`},
		"logit_bias not an object":                  {body: `{"logit_bias":null}`, want: `{"logit_bias":null}`},
		"bad_words":                                 {body: `{"bad_words":["a"]}`, wantErr: errDeprecatedField},
		"stop_token_ids stay allowed":               {body: `{"stop_token_ids":[1]}`, want: `{"stop_token_ids":[1]}`},
		"allowed_token_ids":                         {body: `{"allowed_token_ids":[1]}`, wantErr: errDeprecatedField},
		"chat logprobs alone":                       {chat: true, body: `{"logprobs":true}`, want: `{"logprobs":true}`},
		"chat logprobs with top_logprobs":           {chat: true, body: `{"logprobs":true,"top_logprobs":5}`, wantErr: errDeprecatedField},
		"prompt_logprobs -1":                        {body: `{"prompt_logprobs":-1}`, wantErr: errDeprecatedField},
		"prompt_logprobs on a single token":         {chat: true, body: `{"max_tokens":1,"prompt_logprobs":1}`, wantErr: errDeprecatedField},
		"echo with logprobs on max_tokens 0":        {body: `{"echo":true,"logprobs":1,"max_tokens":0}`, wantErr: errDeprecatedField},
		"chat echo with top_logprobs single token":  {chat: true, body: `{"echo":true,"top_logprobs":1,"max_tokens":1}`, wantErr: errDeprecatedField},
		"prompt logprobs single token before v1.66": {body: `{"echo":true,"logprobs":1,"max_tokens":0}`, beforeV166: true, want: `{"echo":true,"logprobs":1,"max_tokens":0}`, wantDeprecated: []string{"echo", "logprobs"}},
		"messages logprobs":                         {messages: true, body: `{"logprobs":true,"max_tokens":100}`, want: `{"logprobs":true,"max_tokens":100}`},
		"legacy logprobs 5":                         {body: `{"logprobs":5}`, wantErr: errDeprecatedField},
		"top_logprobs":                              {body: `{"top_logprobs":5}`, wantErr: errDeprecatedField},
		"logprob_token_ids":                         {body: `{"logprob_token_ids":[1]}`, wantErr: errDeprecatedField},
		"prompt_logprobs":                           {body: `{"prompt_logprobs":1}`, wantErr: errDeprecatedField},
		"zero log probabilities":                    {body: `{"logprobs":0,"top_logprobs":0,"prompt_logprobs":0}`, want: `{"logprobs":0,"top_logprobs":0,"prompt_logprobs":0}`},
		"decisions token ids":                       {body: `{"echo":true,"logprobs":0,"max_tokens":0,"temperature":0}`, want: `{"echo":true,"logprobs":0,"max_tokens":0,"temperature":0}`},
		"decisions question":                        {chat: true, body: `{"max_tokens":1,"temperature":0,"logprobs":true,"top_logprobs":3,"logprob_token_ids":[1,2,3],"allowed_token_ids":[1,2,3]}`, want: `{"max_tokens":1,"temperature":0,"logprobs":true,"top_logprobs":3,"logprob_token_ids":[1,2,3],"allowed_token_ids":[1,2,3]}`},
		"top_p 0.1":                                 {body: `{"top_p":0.1}`, want: `{"top_p":0.95}`},
		"top_p 0.9":                                 {body: `{"top_p":0.9}`, want: `{"top_p":0.95}`},
		"top_p at the bound":                        {body: `{"top_p":0.95}`, want: `{"top_p":0.95}`},
		"top_p 1":                                   {body: `{"top_p":1}`, want: `{"top_p":1}`},
		"top_p numeric string":                      {body: `{"top_p":"0.5"}`, want: `{"top_p":0.95}`},
		"top_p NaN string":                          {body: `{"top_p":"NaN"}`, wantErr: errNotANumber},
		"min_p 0.5":                                 {body: `{"min_p":0.5}`, want: `{"min_p":0.15}`},
		"min_p at the bound":                        {body: `{"min_p":0.15}`, want: `{"min_p":0.15}`},
		"min_p 0":                                   {body: `{"min_p":0}`, want: `{"min_p":0}`},
		"min_p NaN string":                          {body: `{"min_p":"NaN"}`, wantErr: errNotANumber},
		"top_p and min_p on a single token":         {body: `{"top_p":0.1,"min_p":0.5,"max_tokens":1}`, want: `{"top_p":0.1,"min_p":0.5,"max_tokens":1}`},
		"empty deprecated fields":                   {body: `{"echo":false,"logit_bias":{},"bad_words":[],"allowed_token_ids":null}`, want: `{"echo":false,"logit_bias":{},"bad_words":[],"allowed_token_ids":null}`},
		"deprecated fields on a single token":       {body: `{"echo":true,"logit_bias":{"1":100},"allowed_token_ids":[1],"max_tokens":0}`, want: `{"echo":true,"logit_bias":{"1":100},"allowed_token_ids":[1],"max_tokens":0}`},
		"deprecated fields before v1.66":            {body: `{"use_beam_search":true,"logit_bias":{"1":100},"bad_words":["a"],"allowed_token_ids":[1],"logprobs":2,"temperature":0}`, beforeV166: true, want: `{"use_beam_search":true,"logit_bias":{"1":0.2},"bad_words":["a"],"allowed_token_ids":[1],"logprobs":2,"temperature":0.2}`, wantDeprecated: []string{"use_beam_search", "bad_words", "allowed_token_ids", "logprobs"}},
		"temperature 0":                             {body: `{"temperature":0}`, want: `{"temperature":0.2}`},
		"temperature 0.1":                           {body: `{"temperature":0.1}`, want: `{"temperature":0.2}`},
		"temperature negative":                      {body: `{"temperature":-1}`, want: `{"temperature":0.2}`},
		"temperature numeric string":                {body: `{"temperature":"0"}`, want: `{"temperature":0.2}`},
		"temperature at the bound":                  {body: `{"temperature":0.2}`, want: `{"temperature":0.2}`},
		"temperature above the bound":               {body: `{"temperature":0.7}`, want: `{"temperature":0.7}`},
		"temperature high numeric string":           {body: `{"temperature":"0.7"}`, want: `{"temperature":"0.7"}`},
		"temperature null":                          {body: `{"temperature":null}`, want: `{"temperature":null}`},
		"temperature non-numeric":                   {body: `{"temperature":"hot"}`, wantErr: errNotANumber},
		"top_k pydantic-only numeric string":        {body: `{"top_k":"0__1"}`, wantErr: errNotANumber},
		"logit_bias non-numeric":                    {body: `{"logit_bias":{"1":"x"}}`, wantErr: errNotANumber},
		"max_tokens pydantic-only numeric string":   {body: `{"temperature":0,"max_tokens":"0__1"}`, want: `{"temperature":0.2,"max_tokens":"0__1"}`},
		"temperature false":                         {body: `{"temperature":false}`, want: `{"temperature":0.2}`},
		"top_k true":                                {body: `{"top_k":true}`, want: `{"top_k":20}`},
		"max_tokens true is exempt":                 {body: `{"temperature":0,"max_tokens":true}`, want: `{"temperature":0,"max_tokens":true}`},
		"top_k 1":                                   {body: `{"top_k":1}`, want: `{"top_k":20}`},
		"top_k 19":                                  {body: `{"top_k":19}`, want: `{"top_k":20}`},
		"top_k numeric string":                      {body: `{"top_k":"1"}`, want: `{"top_k":20}`},
		"top_k at the bound":                        {body: `{"top_k":20}`, want: `{"top_k":20}`},
		"top_k disabled":                            {body: `{"top_k":-1}`, want: `{"top_k":-1}`},
		"top_k zero":                                {body: `{"top_k":0}`, want: `{"top_k":0}`},
		"unknown fields survive":                    {body: `{"x":{"y":[1,2]},"temperature":0,"z":"a"}`, want: `{"x":{"y":[1,2]},"temperature":0.2,"z":"a"}`},
		"max_tokens 1 is exempt":                    {body: `{"temperature":0,"top_k":1,"max_tokens":1}`, want: `{"temperature":0,"top_k":1,"max_tokens":1}`},
		"max_tokens 0 is exempt":                    {body: `{"temperature":0,"max_tokens":0,"echo":true}`, want: `{"temperature":0,"max_tokens":0,"echo":true}`},
		"max_tokens 1.0 string is exempt":           {body: `{"temperature":0,"max_tokens":"1.0"}`, want: `{"temperature":0,"max_tokens":"1.0"}`},
		"max_tokens 2 is clamped":                   {body: `{"temperature":0,"max_tokens":2}`, want: `{"temperature":0.2,"max_tokens":2}`},
		"max_tokens null is clamped":                {body: `{"temperature":0,"max_tokens":null}`, want: `{"temperature":0.2,"max_tokens":null}`},
		"chat max_completion_tokens 1":              {chat: true, body: `{"temperature":0,"max_completion_tokens":1}`, want: `{"temperature":0,"max_completion_tokens":1}`},
		"chat max_completion_tokens wins":           {chat: true, body: `{"temperature":0,"max_tokens":1,"max_completion_tokens":8192}`, want: `{"temperature":0.2,"max_tokens":1,"max_completion_tokens":8192}`},
		"chat null max_completion_tokens":           {chat: true, body: `{"temperature":0,"max_tokens":1,"max_completion_tokens":null}`, want: `{"temperature":0,"max_tokens":1,"max_completion_tokens":null}`},
		"completions ignore max_completion_tokens":  {body: `{"temperature":0,"max_tokens":8192,"max_completion_tokens":1}`, want: `{"temperature":0.2,"max_tokens":8192,"max_completion_tokens":1}`},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			endpoint := constants.OpenAILegacyCompletionsEndpoint
			if tc.chat {
				endpoint = constants.OpenAIChatCompletionsEndpoint
			} else if tc.messages {
				endpoint = constants.AnthropicMessagesEndpoint
			}
			got, deprecated, err := enforceWatermark(tc.body, endpoint, !tc.beforeV166)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				fwErr, ok := errors.AsType[*forwarder.Error](err)
				require.True(t, ok)
				assert.Equal(t, http.StatusBadRequest, fwErr.StatusCode)
				return
			}
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, got)
			assert.Equal(t, tc.wantDeprecated, deprecated)
		})
	}
}
