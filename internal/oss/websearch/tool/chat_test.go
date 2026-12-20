// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

package tool

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestStreamsBeforeLateToolCall(t *testing.T) {
	const preamble = `data: {"choices":[{"delta":{"content":"Checking. "}}]}` + "\n\n"
	const answer = `data: {"choices":[{"delta":{"content":"Answer"}}]}` + "\n\ndata: [DONE]"
	resp := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, constants.OpenAIChatCompletionsEndpoint, nil)
	complete := func(w http.ResponseWriter, r *http.Request) error {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return err
		}
		if gjson.GetBytes(body, "messages.0").Exists() {
			assert.Equal(t, "Checking. ", gjson.GetBytes(body, "messages.0.content").String())
			_, err = io.WriteString(w, answer)
			return err
		}
		for _, part := range []string{preamble[:12], preamble[12:]} {
			_, err := io.WriteString(w, part)
			assert.NoError(t, err)
			assert.NoError(t, http.NewResponseController(w).Flush())
		}
		assert.True(t, resp.Flushed)
		assert.Equal(t, preamble, resp.Body.String())
		_, err = io.WriteString(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"terms\"}"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
		return err
	}
	search := func(w http.ResponseWriter, _ *http.Request) error {
		assert.Equal(t, preamble, resp.Body.String())
		w.WriteHeader(http.StatusOK)
		_, err := io.WriteString(w, `{"results":[]}`)
		return err
	}
	require.NoError(t, Run(resp, req, []byte(`{"messages":[],"web_search_options":{}}`), true, complete, search))
	assert.Equal(t, preamble+answer+"\n\n", resp.Body.String())
}
