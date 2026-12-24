// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT

package privatemode

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/edgelesssys/continuum/internal/oss/auth"
	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/edgelesssys/continuum/internal/oss/encbody"
	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/edgelesssys/continuum/internal/oss/secretmanager"
	"github.com/edgelesssys/continuum/internal/oss/websearch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestWebSearchDisabledByDefault(t *testing.T) {
	client := New(auth.APIKey("test-key"))
	_, err := client.StreamChatCompletions(t.Context(), []byte(`{"model":"m","messages":[],"stream":true,"web_search_options":{}}`))
	var apiErr *ResponseError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Contains(t, string(apiErr.Body), "web search is disabled")
}

func TestWebSearch(t *testing.T) {
	const (
		request = `{"model":"m","messages":[{"role":"user","content":"private"}],"web_search_options":{"mode":"auto","max_results":8}`
		call    = `{"role":"assistant","tool_calls":[{"index":0,"id":"id1","type":"function","function":{"name":"web_search","arguments":"{\"query\":\"terms\",\"mode\":\"deep\",\"max_results\":50}"}}]}`
		results = `{"results":[{"text":"a result"}]}`
		answer  = `{"role":"assistant","content":"answer"}`
	)
	for _, name := range []string{"unary", "stream", "rate limited", "close during search", "JWT"} {
		t.Run(name, func(t *testing.T) {
			secret := secretmanager.Secret{ID: "test", Data: bytes.Repeat([]byte{1}, 32)}
			started, canceled := make(chan struct{}), make(chan struct{})
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == websearch.Endpoint {
					assert.NotEqual(t, "JWT", name)
					assert.Equal(t, "POST", r.Method)
					assert.Equal(t, "Bearer test-key", r.Header.Get("Authorization"))
					assert.Equal(t, constants.PrivatemodeClientSDK, r.Header.Get(constants.PrivatemodeClientHeader))
					assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
					for _, header := range []string{"Cookie", "X-Extra", constants.PrivatemodeSecretIDHeader, constants.PrivatemodeContentLengthTokensHeader} {
						assert.Empty(t, r.Header.Get(header))
					}
					body, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					assert.JSONEq(t, `{"query":"terms","max_results":8}`, string(body))
					switch name {
					case "rate limited":
						w.Header().Set("Retry-After", "10")
						http.Error(w, "slow down", http.StatusTooManyRequests)
					case "close during search":
						close(started)
						select {
						case <-r.Context().Done():
							close(canceled)
						case <-time.After(5 * time.Second):
							t.Error("search was not canceled")
						}
					default:
						_, _ = io.WriteString(w, results)
					}
					return
				}
				assert.Equal(t, constants.OpenAIChatCompletionsEndpoint, r.URL.Path)
				assert.Equal(t, "private", r.Header.Get("Cookie"))
				assert.Equal(t, "chat only", r.Header.Get("X-Extra"))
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
				assert.Equal(t, "web_search", chat.Get("tools.0.function.name").String())
				assert.Equal(t, "auto", chat.Get("tool_choice").String())
				message, finish := call, "tool_calls"
				if chat.Get("messages.1").Exists() {
					assert.Equal(t, "id1", chat.Get("messages.1.tool_calls.0.id").String())
					assert.Equal(t, "id1", chat.Get("messages.2.tool_call_id").String())
					assert.JSONEq(t, results, chat.Get("messages.2.content").String())
					message, finish = answer, "stop"
					w.Header().Set("X-Request-ID", "final")
				}
				if chat.Get("stream").Bool() {
					w.Header().Set("Content-Type", "text/event-stream")
					data := `data: {"choices":[{"delta":` + message + `,"finish_reason":"` + finish + `"}]}` + "\n\ndata: [DONE]\n\n"
					if name == "close during search" {
						data = `data: {"choices":[{"delta":{"content":"checking"}}]}` + "\n\n" + data
					}
					resp := &forwarder.StreamingResponse{Header: w.Header(), StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}
					assert.NoError(t, se.EncryptSSEResponse(resp, constants.MaxSSEEventBytes))
					defer resp.Body.Close()
					assert.NoError(t, forwarder.SendResponse(w, resp))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				resp := &forwarder.UnaryResponse{Header: w.Header(), StatusCode: 200, Body: []byte(`{"choices":[{"message":` + message + `,"finish_reason":"` + finish + `"}]}`)}
				assert.NoError(t, se.EncryptUnaryResponse(resp))
				assert.NoError(t, forwarder.SendResponse(w, resp))
			}))
			defer gateway.Close()
			client := New(auth.APIKey("test-key")).WithAPIBaseURL(gateway.URL).
				WithExperimentalWebSearch(true).
				WithExtraHTTPHeaders(http.Header{"X-Extra": {"chat only"}})
			client.currentSecret = secret
			opts := RequestOptions{Header: http.Header{"Cookie": {"private"}}}
			if name == "JWT" {
				client.SetCredential(auth.JWT("jwt"))
				_, err := client.ChatCompletionsWithOptions(t.Context(), []byte(request+"}"), opts)
				require.ErrorContains(t, err, "requires an API key")
				return
			}
			if name == "unary" {
				resp, err := client.ChatCompletionsWithOptions(t.Context(), []byte(request+"}"), opts)
				require.NoError(t, err)
				assert.Equal(t, "final", resp.Header.Get("X-Request-ID"))
				assert.JSONEq(t, answer, gjson.GetBytes(resp.Body, "choices.0.message").Raw)
				return
			}
			stream, err := client.StreamChatCompletionsWithOptions(t.Context(), []byte(request+`,"stream":true}`), opts)
			if name == "rate limited" {
				var apiErr *ResponseError
				require.ErrorAs(t, err, &apiErr)
				assert.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
				assert.Equal(t, "10", apiErr.Header.Get("Retry-After"))
				assert.Equal(t, "slow down\n", string(apiErr.Body))
				return
			}
			require.NoError(t, err)
			defer stream.Close()
			chunk, err := stream.Next()
			require.NoError(t, err)
			if name == "close during search" {
				assert.Equal(t, "checking", gjson.GetBytes(chunk, "choices.0.delta.content").String())
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("search did not start")
				}
				require.NoError(t, stream.Close())
				select {
				case <-canceled:
				case <-time.After(5 * time.Second):
					t.Fatal("closing stream did not cancel search")
				}
				return
			}
			assert.Equal(t, "final", stream.Header.Get("X-Request-ID"))
			assert.JSONEq(t, answer, gjson.GetBytes(chunk, "choices.0.delta").Raw)
			_, err = stream.Next()
			require.ErrorIs(t, err, io.EOF)
		})
	}
}
