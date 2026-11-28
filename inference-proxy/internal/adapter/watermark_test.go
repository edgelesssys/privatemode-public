package adapter_test

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edgelesssys/continuum/inference-proxy/internal/adapter"
	"github.com/edgelesssys/continuum/inference-proxy/internal/adapter/adaptertest"
	"github.com/edgelesssys/continuum/inference-proxy/internal/adapter/anthropic"
	"github.com/edgelesssys/continuum/inference-proxy/internal/adapter/openai"
	"github.com/edgelesssys/continuum/inference-proxy/internal/encforward"
	"github.com/edgelesssys/continuum/inference-proxy/internal/secrets"
	"github.com/edgelesssys/continuum/internal/oss/compat"
	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/edgelesssys/continuum/internal/oss/encbody"
	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestWatermarkEnforcement(t *testing.T) {
	salt := `"cache_salt":"` + strings.Repeat("a", 32) + `"`
	testCases := map[string]struct {
		endpoint         string
		body             string
		enforce          bool
		rejectDeprecated bool
		wantStatus       int
		wantTemperature  float64
	}{
		"chat clamps temperature": {
			endpoint: constants.OpenAIChatCompletionsEndpoint, enforce: true,
			body: `{"temperature":0,` + salt + `}`, wantStatus: http.StatusOK, wantTemperature: 0.2,
		},
		"legacy completions clamp temperature": {
			endpoint: constants.OpenAILegacyCompletionsEndpoint, enforce: true,
			body: `{"temperature":0,` + salt + `}`, wantStatus: http.StatusOK, wantTemperature: 0.2,
		},
		"chat takes max_completion_tokens over max_tokens": {
			endpoint: constants.OpenAIChatCompletionsEndpoint, enforce: true,
			body: `{"temperature":0,"max_tokens":1,"max_completion_tokens":8192,` + salt + `}`, wantStatus: http.StatusOK, wantTemperature: 0.2,
		},
		"legacy completions ignore max_completion_tokens": {
			endpoint: constants.OpenAILegacyCompletionsEndpoint, enforce: true,
			body: `{"temperature":0,"max_tokens":8192,"max_completion_tokens":1,` + salt + `}`, wantStatus: http.StatusOK, wantTemperature: 0.2,
		},
		"chat single token keeps temperature": {
			endpoint: constants.OpenAIChatCompletionsEndpoint, enforce: true,
			body: `{"temperature":0,"max_completion_tokens":1,` + salt + `}`, wantStatus: http.StatusOK, wantTemperature: 0,
		},
		"messages clamp temperature": {
			endpoint: constants.AnthropicMessagesEndpoint, enforce: true,
			body: `{"temperature":0,"max_tokens":100,` + salt + `}`, wantStatus: http.StatusOK, wantTemperature: 0.2,
		},
		"chat rejects watermarking false": {
			endpoint: constants.OpenAIChatCompletionsEndpoint, enforce: true,
			body: `{"watermarking":false,` + salt + `}`, wantStatus: http.StatusBadRequest,
		},
		"messages reject watermarking false": {
			endpoint: constants.AnthropicMessagesEndpoint, enforce: true,
			body: `{"watermarking":false,` + salt + `}`, wantStatus: http.StatusBadRequest,
		},
		"chat forwards beam search before v1.66": {
			endpoint: constants.OpenAIChatCompletionsEndpoint, enforce: true,
			body: `{"use_beam_search":true,"temperature":0,` + salt + `}`, wantStatus: http.StatusOK, wantTemperature: 0.2,
		},
		"chat rejects beam search from v1.66": {
			endpoint: constants.OpenAIChatCompletionsEndpoint, enforce: true, rejectDeprecated: true,
			body: `{"use_beam_search":true,` + salt + `}`, wantStatus: http.StatusBadRequest,
		},
		"messages reject bad_words from v1.66": {
			endpoint: constants.AnthropicMessagesEndpoint, enforce: true, rejectDeprecated: true,
			body: `{"bad_words":["a"],"max_tokens":100,` + salt + `}`, wantStatus: http.StatusBadRequest,
		},
		"without enforcement nothing changes": {
			endpoint: constants.OpenAIChatCompletionsEndpoint,
			body:     `{"temperature":0,"watermarking":false,` + salt + `}`, wantStatus: http.StatusOK, wantTemperature: 0,
		},
	}

	ocspFile := filepath.Join(t.TempDir(), "ocsp.json")
	require.NoError(t, os.WriteFile(ocspFile, []byte("[]"), 0o600))
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			upstreamBodies := make(chan string, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				upstreamBodies <- string(body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))
			defer upstream.Close()
			log := slog.New(slog.DiscardHandler)
			plain := forwarder.New(upstream.Client(), strings.TrimPrefix(upstream.URL, "http://"), "http", forwarder.UpstreamModel, log)
			secret := bytes.Repeat([]byte{1}, 32)
			secrets := &adaptertest.Secrets{SecretMap: map[string][]byte{"some-id": secret}}
			f := encforward.New(plain, secrets)
			tasks := []string{constants.WorkloadTaskGenerate}
			openaiAdapter, err := openai.New(tasks, secrets, ocspFile, f, nil, log)
			require.NoError(t, err)
			openaiAdapter.EnforceWatermarking = tc.enforce
			openaiAdapter.RejectDeprecatedWatermarkFields = tc.rejectDeprecated
			anthropicAdapter, err := anthropic.New(tasks, secrets, ocspFile, f, nil, log)
			require.NoError(t, err)
			anthropicAdapter.EnforceWatermarking = tc.enforce
			anthropicAdapter.RejectDeprecatedWatermarkFields = tc.rejectDeprecated
			mux := http.NewServeMux()
			openaiAdapter.RegisterRoutes(mux)
			anthropicAdapter.RegisterRoutes(mux)

			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.endpoint, strings.NewReader(tc.body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set(constants.PrivatemodeSecretIDHeader, "some-id")
			client, err := encbody.InitializeClientExchange(secret)
			require.NoError(t, err)
			require.NoError(t, client.EncryptRequest(r, nil))
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)

			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			if tc.wantStatus != http.StatusOK {
				assert.Empty(t, upstreamBodies, "rejected requests must not reach the workload")
				return
			}
			require.Len(t, upstreamBodies, 1)
			assert.InDelta(t, tc.wantTemperature, gjson.Get(<-upstreamBodies, "temperature").Float(), 1e-9)
		})
	}
}

func TestNewSetsWatermarkEnforcement(t *testing.T) {
	ocspFile := filepath.Join(t.TempDir(), "ocsp.json")
	require.NoError(t, os.WriteFile(ocspFile, []byte("[]"), 0o600))
	log := slog.New(slog.DiscardHandler)
	plain := forwarder.New(http.DefaultClient, "localhost:1", "http", forwarder.UpstreamModel, log)
	adapters, err := adapter.New([]string{adapter.InferenceAPIOpenAI, adapter.InferenceAPIAnthropic},
		[]string{constants.WorkloadTaskGenerate}, secrets.New(nil), ocspFile, plain, nil, true, log)
	require.NoError(t, err)
	require.Len(t, adapters, 2)

	rejectDeprecated := compat.AtLeastMajorMinor(constants.Version(), 1, 66)
	o, ok := adapters[0].(*openai.Adapter)
	require.True(t, ok)
	assert.True(t, o.EnforceWatermarking)
	assert.Equal(t, rejectDeprecated, o.RejectDeprecatedWatermarkFields)
	a, ok := adapters[1].(*anthropic.Adapter)
	require.True(t, ok)
	assert.True(t, a.EnforceWatermarking)
	assert.Equal(t, rejectDeprecated, a.RejectDeprecatedWatermarkFields)
}
