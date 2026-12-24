// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

package server

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/edgelesssys/continuum/internal/oss/encbody"
	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/edgelesssys/continuum/internal/oss/secretmanager"
	"github.com/edgelesssys/continuum/internal/oss/websearch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestWebSearch(t *testing.T) {
	const (
		first       = `{"id":"c1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"terms\",\"extra\":\"ignored\"}"}}`
		second      = `{"id":"c2","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"other\"}"}}`
		third       = `{"id":"c3","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"follow-up\"}"}}`
		fourth      = `{"id":"c4","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"last\"}"}}`
		answer      = `{"choices":[{"message":{"role":"assistant","content":"answer"}}],"usage":{"total_tokens":42}}`
		stream      = "data: {\"choices\":[{\"delta\":{\"content\":\"answer\"}}]}\n\ndata: [DONE]\n\n"
		streamCalls = `data: {"choices":[{"delta":{"role":"assistant","reasoning":"plan"}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"ter"}},{"index":1,"id":"c2","type":"function","function":{"name":"web_search","arguments":"{\"query\":"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"other\"}"}},{"index":0,"function":{"arguments":"ms\",\"extra\":\"ignored\"}"}}]},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"total_tokens":99}}

data: [DONE]

`
	)
	calls := func(args ...string) string {
		return `{"choices":[{"message":{"role":"assistant","tool_calls":[` + strings.Join(args, ",") + `]},"finish_reason":"tool_calls"}]}`
	}
	callForQuery := map[string]string{"terms": first, "other": second, "follow-up": third, "last": fourth}
	for name, tc := range map[string]struct {
		// Each entry is either a model response or the query expected at the search endpoint.
		steps       []string
		maxResults  int
		stream      bool
		searchError int
		wantStatus  int
	}{
		"direct":                 {steps: []string{answer}, wantStatus: 200},
		"direct stream":          {steps: []string{stream}, stream: true, wantStatus: 200},
		"single":                 {steps: []string{calls(first), "terms", answer}, wantStatus: 200},
		"batch and follow-up":    {steps: []string{calls(first, second), "terms", "other", calls(third), "follow-up", answer}, maxResults: 1, wantStatus: 200},
		"streamed batch":         {steps: []string{streamCalls, "terms", "other", stream}, stream: true, wantStatus: 200},
		"streamed follow-up":     {steps: []string{streamCalls, "terms", "other", streamCalls, "terms", "other", stream}, maxResults: 10, stream: true, wantStatus: 200},
		"limit across batches":   {steps: []string{calls(first, second), "terms", "other", calls(third, fourth, first), "follow-up", "last", answer}, wantStatus: 200},
		"limit across turns":     {steps: []string{calls(first), "terms", calls(second), "other", calls(third), "follow-up", calls(fourth), "last", answer}, wantStatus: 200},
		"access denied":          {steps: []string{calls(first), "terms"}, searchError: 403, wantStatus: 403},
		"rate limited mid-batch": {steps: []string{streamCalls, "terms", "other"}, stream: true, searchError: 429, wantStatus: 429},
		"invalid second call":    {steps: []string{calls(first, strings.Replace(second, "web_search", "other_tool", 1))}, wantStatus: 502},
		"duplicate ID":           {steps: []string{calls(first, first)}, wantStatus: 502},
		"truncated call":         {steps: []string{strings.Replace(calls(first), `"finish_reason":"tool_calls"`, `"finish_reason":"length"`, 1)}, wantStatus: 502},
		"incomplete stream":      {steps: []string{strings.TrimSuffix(streamCalls, "data: [DONE]\n\n")}, stream: true, wantStatus: 502},
	} {
		t.Run(name, func(t *testing.T) {
			options, wantLimit := `{}`, "5"
			if tc.maxResults != 0 {
				wantLimit = strconv.Itoa(tc.maxResults)
				options = `{"max_results":` + wantLimit + `}`
			}
			secret := secretmanager.Secret{ID: "123", Data: bytes.Repeat([]byte{0x42}, 32)}
			var requests atomic.Int32
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				step := int(requests.Add(1)) - 1
				if !assert.Less(t, step, len(tc.steps)) {
					return
				}
				response := tc.steps[step]
				assert.Equal(t, "Bearer "+testAPIKey, r.Header.Get("Authorization"))
				assert.Equal(t, constants.PrivatemodeClientProxy, r.Header.Get(constants.PrivatemodeClientHeader))
				if r.URL.Path == websearch.Endpoint {
					assert.Equal(t, websearch.Endpoint, r.RequestURI)
					assert.Empty(t, r.Header.Get("Cookie"))
					assert.Empty(t, r.Header.Get(constants.PrivatemodeSecretIDHeader))
					assert.Empty(t, r.Header.Get(constants.PrivatemodeContentLengthTokensHeader))
					body, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					assert.JSONEq(t, `{"query":"`+response+`","max_results":`+wantLimit+`}`, string(body))
					if tc.searchError != 0 && step == len(tc.steps)-1 {
						w.Header().Set("Retry-After", "42")
						http.Error(w, "search rejected", tc.searchError)
						return
					}
					_, _ = io.WriteString(w, `{"results":[{"text":"result for `+response+`"}]}`)
					return
				}
				assert.Equal(t, constants.OpenAIChatCompletionsEndpoint, r.URL.Path)
				se, err := encbody.InitializeServerExchange(secret.Data, r)
				if !assert.NoError(t, err) {
					return
				}
				_, err = se.DecryptRequest(r)
				if !assert.NoError(t, err) {
					return
				}
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				chat := gjson.ParseBytes(body)
				assert.False(t, chat.Get("web_search_options").Exists())
				assert.Equal(t, "private conversation", chat.Get("messages.0.content").String())
				assert.Equal(t, "web_search", chat.Get("tools.0.function.name").String())
				chars := len(chat.Get("tools").Raw) + len(chat.Get("messages").Raw)
				assert.Equal(t, strconv.Itoa(chars/constants.ShardKeyCharsPerToken), r.Header.Get(constants.PrivatemodeContentLengthTokensHeader))
				assert.Equal(t, tc.stream, chat.Get("stream").Bool())
				assert.Equal(t, tc.stream, chat.Get("stream_options.include_usage").Bool())
				assert.Equal(t, "text", chat.Get("response_format.type").String())
				// Every previous request contributes one message, either the model's
				// batch of calls or the corresponding result for a single query.
				messages := chat.Get("messages").Array()
				if !assert.Len(t, messages, step+1) {
					return
				}
				searches := 0
				for i := 0; i < step; {
					assistant := messages[i+1]
					assert.Equal(t, "assistant", assistant.Get("role").String())
					if tc.stream {
						assert.Equal(t, "plan", assistant.Get("reasoning").String())
					}
					i++
					for _, call := range assistant.Get("tool_calls").Array() {
						if !assert.Less(t, i, step, "tool call without a result") {
							return
						}
						query := tc.steps[i]
						assert.JSONEq(t, callForQuery[query], call.Raw)
						msg := messages[i+1]
						assert.Equal(t, "tool", msg.Get("role").String())
						assert.Equal(t, call.Get("id").String(), msg.Get("tool_call_id").String())
						assert.JSONEq(t, `{"results":[{"text":"result for `+query+`"}]}`, msg.Get("content").String())
						i++
						searches++
					}
				}
				wantChoice := "auto"
				if searches == 4 {
					wantChoice = "none"
				}
				assert.Equal(t, wantChoice, chat.Get("tool_choice").String())
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
					resp := &forwarder.StreamingResponse{Header: w.Header(), StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}
					assert.NoError(t, se.EncryptSSEResponse(resp, constants.MaxSSEEventBytes))
					defer resp.Body.Close()
					assert.NoError(t, forwarder.SendResponse(w, resp))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				resp := &forwarder.UnaryResponse{Header: w.Header(), StatusCode: 200, Body: []byte(response)}
				assert.NoError(t, se.EncryptUnaryResponse(resp))
				assert.NoError(t, forwarder.SendResponse(w, resp))
			}))
			defer gateway.Close()

			s := newTestServer(secret, gateway.Listener.Addr().String(), "")
			s.clientID = constants.PrivatemodeClientProxy
			s.apiKeyFallback = APIKeyFallbackIfPlaceholder
			s.experimentalWebSearch = true
			body := `{"model":"m","messages":[{"role":"user","content":"private conversation"}],"response_format":{"type":"text"},"web_search_options":` + options
			if tc.stream {
				body += `,"stream":true,"stream_options":{"include_usage":true}`
			}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, constants.OpenAIChatCompletionsEndpoint+"?private=value", strings.NewReader(body+"}"))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Cookie", "private=value")
			req.Header.Set("Authorization", "Bearer placeholder")
			resp := httptest.NewRecorder()
			s.GetHandler().ServeHTTP(resp, req)
			require.Equal(t, tc.wantStatus, resp.Code, resp.Body.String())
			assert.Equal(t, len(tc.steps), int(requests.Load()))
			switch {
			case tc.searchError != 0:
				assert.Equal(t, "42", resp.Header().Get("Retry-After"))
				assert.Equal(t, "search rejected\n", resp.Body.String())
			case tc.stream && tc.wantStatus == http.StatusOK:
				assert.Equal(t, "text/event-stream", resp.Header().Get("Content-Type"))
				assert.Equal(t, stream, resp.Body.String())
			case tc.wantStatus == http.StatusOK:
				assert.JSONEq(t, answer, resp.Body.String())
			}
		})
	}
}

func TestNullWebSearchOptionsLeaveClientToolsAlone(t *testing.T) {
	secret := secretmanager.Secret{ID: "123", Data: bytes.Repeat([]byte{0x42}, 32)}
	gateway := fullEncryptionStubServer(secret, func(r *http.Request) (map[string]string, error) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.False(t, gjson.GetBytes(body, "web_search_options").Exists())
		assert.Equal(t, "local", gjson.GetBytes(body, "tools.0.function.name").String())
		return map[string]string{"answer": "ok"}, nil
	})
	defer gateway.Close()
	s := newTestServer(secret, gateway.Listener.Addr().String(), "")
	const body = `{"model":"m","messages":[],"web_search_options":null,"tools":[{"type":"function","function":{"name":"local"}}]}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, constants.OpenAIChatCompletionsEndpoint, strings.NewReader(body))
	resp := httptest.NewRecorder()
	s.GetHandler().ServeHTTP(resp, req)
	assert.Equal(t, http.StatusOK, resp.Code)
	assert.JSONEq(t, `{"answer":"ok"}`, resp.Body.String())
}

func TestWebSearchDisabledByDefault(t *testing.T) {
	s := newTestServer(secretmanager.Secret{}, "", "")
	s.sm = nil // Reject the request before the first encrypted inference.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, constants.OpenAIChatCompletionsEndpoint,
		strings.NewReader(`{"model":"m","messages":[],"web_search_options":{}}`))
	resp := httptest.NewRecorder()
	s.GetHandler().ServeHTTP(resp, req)
	assert.Equal(t, http.StatusBadRequest, resp.Code)
	assert.Contains(t, resp.Body.String(), "web search is disabled")
}

func TestWebSearchIsProxyInternal(t *testing.T) {
	s := newTestServer(secretmanager.Secret{}, "", "")
	s.experimentalWebSearch = true
	s.sm = nil // No request should reach encryption or forwarding.
	for _, tc := range []struct {
		path, body string
		status     int
	}{
		{websearch.Endpoint, `{"query":"terms"}`, http.StatusNotFound},
		{constants.OpenAIChatCompletionsEndpoint, `{"web_search_options":false}`, http.StatusBadRequest},
		{constants.OpenAIChatCompletionsEndpoint, `{"web_search_options":{"mode":"deep"}}`, http.StatusBadRequest},
		{constants.OpenAIChatCompletionsEndpoint, `{"web_search_options":{"mode":null}}`, http.StatusBadRequest},
		{constants.OpenAIChatCompletionsEndpoint, `{"web_search_options":{"max_results":0}}`, http.StatusBadRequest},
		{constants.OpenAIChatCompletionsEndpoint, `{"web_search_options":{"max_results":11}}`, http.StatusBadRequest},
		{constants.OpenAIChatCompletionsEndpoint, `{"web_search_options":{"max_results":2.5}}`, http.StatusBadRequest},
		{constants.OpenAIChatCompletionsEndpoint, `{"web_search_options":{"max_results":"3"}}`, http.StatusBadRequest},
		{constants.OpenAIChatCompletionsEndpoint, `{"web_search_options":{"max_results":null}}`, http.StatusBadRequest},
		{constants.OpenAIChatCompletionsEndpoint, `{"web_search_options":{},"tools":[{}]}`, http.StatusBadRequest},
		{constants.OpenAIChatCompletionsEndpoint, `{"web_search_options":{},"n":2}`, http.StatusBadRequest},
		{constants.OpenAILegacyCompletionsEndpoint, `{"web_search_options":{}}`, http.StatusBadRequest},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader(tc.body))
		resp := httptest.NewRecorder()
		s.GetHandler().ServeHTTP(resp, req)
		assert.Equal(t, tc.status, resp.Code)
	}
}
