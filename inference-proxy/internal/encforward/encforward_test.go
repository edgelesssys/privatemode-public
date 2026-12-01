package encforward

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/edgelesssys/continuum/inference-proxy/internal/secrets"
	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/edgelesssys/continuum/internal/oss/encbody"
	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/edgelesssys/continuum/internal/oss/mutators"
	"github.com/edgelesssys/continuum/internal/oss/openai"
	"github.com/edgelesssys/continuum/internal/oss/requestid"
	"github.com/edgelesssys/continuum/internal/usagecollector"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestForwardEncrypted(t *testing.T) {
	unaryResponse := []byte(`{"answer":42}`)
	sseResponse := []byte("data: hello\n\ndata: world\n\n")
	cases := map[string]struct {
		mappedResponse    forwarder.Response
		expectedPlaintext []byte
	}{
		"unary": {
			mappedResponse: &forwarder.UnaryResponse{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": []string{"application/json"},
				},
				Body: unaryResponse,
			},
			expectedPlaintext: unaryResponse,
		},
		"streaming": {
			mappedResponse: &forwarder.StreamingResponse{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type": []string{"text/event-stream"},
				},
				Body: io.NopCloser(bytes.NewReader(sseResponse)),
			},
			expectedPlaintext: sseResponse,
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			secret := bytes.Repeat([]byte{0x01}, 32)
			r, client := buildEncryptedRequest(t, secret, `{"model":"gpt"}`, "/v1/chat/completions")

			plainForwarder := &fakePlainForwarder{}
			f := New(plainForwarder, &fakeSecretGetter{secret: secret})

			postDecryptCalled := false
			postDecrypt := func(*http.Request) error {
				postDecryptCalled = true
				return nil
			}

			preEncrypt := func(*http.Response) (forwarder.Response, error) {
				return tc.mappedResponse, nil
			}

			f.ForwardEncrypted(httptest.NewRecorder(), r, postDecrypt, preEncrypt)
			require.True(plainForwarder.called)

			// Run request mutator, as [forwarder.Forwarder] would
			require.NoError(plainForwarder.reqMutator(r))
			assert.True(postDecryptCalled)
			plainReq, err := io.ReadAll(r.Body)
			require.NoError(err)
			assert.JSONEq(`{"model":"gpt"}`, string(plainReq))

			// Run response mapper, as [forwarder.Forwarder] would
			out, err := plainForwarder.mapper(&http.Response{Header: http.Header{}})
			require.NoError(err)

			httpResp := &http.Response{Header: out.GetHeader().Clone(), Body: responseBody(t, out)}
			ds, err := client.DecryptResponse(httpResp, constants.MaxEncryptedFrameSize)
			require.NoError(err)
			plainResp, err := io.ReadAll(ds.Body)
			require.NoError(err)
			require.NoError(ds.Body.Close())
			assert.Equal(tc.expectedPlaintext, plainResp)
		})
	}
}

func TestWorkloadHeaders(t *testing.T) {
	secret := bytes.Repeat([]byte{0x01}, 32)
	dropped := map[string]string{
		"X-Session-ID":                          "session",
		"X-Vllm-Priority":                       "-100",
		"X-Data-Parallel-Rank":                  "1",
		"User-Agent":                            "client/1.0",
		"Authorization":                         "Bearer key",
		"Traceparent":                           "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		usagecollector.PrivatemodeUsageIDHeader: "usage",
	}
	cases := map[string]struct {
		forward  func(f Forwarder, r *http.Request, mutator forwarder.RequestMutator)
		buildReq func(t *testing.T) *http.Request
	}{
		"encrypted": {
			forward: func(f Forwarder, r *http.Request, mutator forwarder.RequestMutator) {
				f.ForwardEncrypted(httptest.NewRecorder(), r, mutator, forwarder.PassthroughResponseMapper)
			},
			buildReq: func(t *testing.T) *http.Request {
				r, _ := buildEncryptedRequest(t, secret, `{"model":"gpt"}`, "/v1/chat/completions")
				return r
			},
		},
		"plain": {
			forward: func(f Forwarder, r *http.Request, mutator forwarder.RequestMutator) {
				f.ForwardPlain(httptest.NewRecorder(), r, mutator, forwarder.PassthroughResponseMapper)
			},
			buildReq: func(t *testing.T) *http.Request {
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
				r.Header.Set("Content-Type", "application/json")
				return r
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			r := tc.buildReq(t)
			r.Header.Set("Accept", "text/event-stream")
			r.Header.Set(requestid.Header, "request")
			for h, v := range dropped {
				r.Header.Set(h, v)
			}

			plainForwarder := &fakePlainForwarder{}
			// The adapter's mutator still sees every header.
			mutator := func(r *http.Request) error {
				for h, v := range dropped {
					assert.Equal(v, r.Header.Get(h), h)
				}
				return nil
			}
			tc.forward(New(plainForwarder, &fakeSecretGetter{secret: secret}), r, mutator)
			require.True(plainForwarder.called)
			require.NoError(plainForwarder.reqMutator(r))

			assert.Equal("application/json", r.Header.Get("Content-Type"))
			assert.Equal("text/event-stream", r.Header.Get("Accept"))
			assert.Equal("request", r.Header.Get(requestid.Header))
			for h := range dropped {
				assert.Empty(r.Header.Values(h), h)
			}
		})
	}
}

func TestForwardEncryptedValidation(t *testing.T) {
	testCases := map[string]struct {
		encrypted    bool
		secretID     string
		secretErr    error
		expectedBody string
	}{
		"not encrypted": {
			encrypted:    false,
			expectedBody: "request must be encrypted",
		},
		"missing secret ID": {
			encrypted:    true,
			secretID:     "",
			expectedBody: "request must contain secret ID",
		},
		"secret lookup fails": {
			encrypted:    true,
			secretID:     "some-id",
			secretErr:    secrets.ErrSecretNotFound,
			expectedBody: constants.ErrorNoSecretForID,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)

			plainForwarder := &fakePlainForwarder{}
			f := New(plainForwarder, &fakeSecretGetter{secretErr: tc.secretErr})

			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, constants.OpenAIChatCompletionsEndpoint, http.NoBody)
			r.Header.Set(constants.PrivatemodeVersionHeader, constants.Version())
			if tc.encrypted {
				r.Header.Set("Content-Type", encbody.ContentType)
			}
			if tc.secretID != "" {
				r.Header.Set(constants.PrivatemodeSecretIDHeader, tc.secretID)
			}

			w := httptest.NewRecorder()
			f.ForwardEncrypted(
				w, r,
				forwarder.NoRequestMutation,
				func(*http.Response) (forwarder.Response, error) { return nil, nil },
			)

			assert.Equal(http.StatusBadRequest, w.Code)
			assert.Contains(w.Body.String(), tc.expectedBody)
			assert.False(plainForwarder.called, "plain forwarder must not be called when preflight fails")
		})
	}
}

func TestValidatePromptTokens(t *testing.T) {
	for name, tc := range map[string]struct {
		endpoint     string
		version      string
		body         string
		clientHeader string
		modelName    string
		wantErr      bool
	}{
		"matching completion":             {endpoint: constants.OpenAILegacyCompletionsEndpoint, version: "v1.47.0", body: `{"prompt":"abcdefgh"}`, clientHeader: "2"},
		"matching embedding":              {endpoint: constants.OpenAIEmbeddingsEndpoint, version: "v1.58.0", body: `{"input":"abcdefgh"}`, clientHeader: "2"},
		"matching audio":                  {endpoint: constants.OpenAITranscriptionsEndpoint, version: "v1.58.0", body: "audio", clientHeader: "348"},
		"audio seconds instead of tokens": {endpoint: constants.OpenAITranscriptionsEndpoint, version: "v1.58.0", body: "audio", clientHeader: "1", wantErr: true},
		"matching whisper":                {endpoint: constants.OpenAITranscriptionsEndpoint, version: "v1.58.0", modelName: "openai/whisper-large-v3", body: "audio", clientHeader: "100"},
		"matching whisper alias":          {endpoint: constants.OpenAITranscriptionsEndpoint, version: "v1.58.0", modelName: "whisper-large-v3", body: "audio", clientHeader: "100"},
		"matching voxtral":                {endpoint: constants.OpenAITranscriptionsEndpoint, version: "v1.58.0", modelName: "voxtral-mini-3b", body: "audio", clientHeader: "348"},
		"wrong model estimate":            {endpoint: constants.OpenAITranscriptionsEndpoint, version: "v1.58.0", modelName: "whisper-large-v3", body: "audio", clientHeader: "348", wantErr: true},
		"matching unstructured":           {endpoint: constants.UnstructuredGeneralEndpoint, version: "v1.58.0", body: "document content", clientHeader: "0"},
		"nonzero unstructured":            {endpoint: constants.UnstructuredGeneralEndpoint, version: "v1.58.0", body: "document content", clientHeader: "4", wantErr: true},
		"v1.46 missing header":            {endpoint: constants.OpenAIChatCompletionsEndpoint, version: "v1.46.0"},
		"v1.46 ignores header":            {endpoint: constants.OpenAIChatCompletionsEndpoint, version: "v1.46.0", clientHeader: "invalid"},
		"v1.47 missing completion header": {endpoint: constants.OpenAILegacyCompletionsEndpoint, version: "v1.47.0", wantErr: true},
		"v1.47 chat mismatch":             {endpoint: constants.OpenAIChatCompletionsEndpoint, version: "v1.47.0", body: `{"messages":[{"role":"user","content":"hello"}]}`, clientHeader: "7", wantErr: true},
		"v1.47 missing messages header":   {endpoint: constants.AnthropicMessagesEndpoint, version: "v1.47.0", wantErr: true},
		"v1.57 missing embedding header":  {endpoint: constants.OpenAIEmbeddingsEndpoint, version: "v1.57.0"},
		"v1.57 missing audio header":      {endpoint: constants.OpenAITranscriptionsEndpoint, version: "v1.57.0"},
		"v1.58 missing embedding header":  {endpoint: constants.OpenAIEmbeddingsEndpoint, version: "v1.58.0", wantErr: true},
		"v1.58 missing audio header":      {endpoint: constants.OpenAITranscriptionsEndpoint, version: "v1.58.0", wantErr: true},
		"underreported":                   {endpoint: constants.OpenAILegacyCompletionsEndpoint, version: "v1.57.0", body: `{"prompt":"abcdefgh"}`, clientHeader: "1", wantErr: true},
		"overreported":                    {endpoint: constants.OpenAILegacyCompletionsEndpoint, version: "v1.57.0", body: `{"prompt":"abcdefgh"}`, clientHeader: "3", wantErr: true},
		"negative":                        {endpoint: constants.OpenAILegacyCompletionsEndpoint, version: "v1.57.0", clientHeader: "-1", wantErr: true},
		"invalid":                         {endpoint: constants.OpenAILegacyCompletionsEndpoint, version: "v1.57.0", clientHeader: "invalid", wantErr: true},
		"overflow":                        {endpoint: constants.OpenAILegacyCompletionsEndpoint, version: "v1.57.0", clientHeader: "9223372036854775808", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.endpoint, strings.NewReader(tc.body))
			r.Header.Set(constants.PrivatemodeVersionHeader, tc.version)
			r.Header.Set(constants.PrivatemodeTargetModel, tc.modelName)
			if tc.clientHeader != "" {
				r.Header.Set(constants.PrivatemodeContentLengthTokensHeader, tc.clientHeader)
			}

			err := validatePromptTokens(r)
			if tc.wantErr {
				assert.Error(t, err)
				assert.Equal(t, http.StatusBadRequest, forwarder.StatusFromError(err))
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestForwardEncryptedTokenMismatch(t *testing.T) {
	require := require.New(t)

	secret := bytes.Repeat([]byte{0x01}, 32)
	r, _ := buildEncryptedRequest(t, secret, `{"model":"gpt","prompt":"abcdefgh"}`, constants.OpenAILegacyCompletionsEndpoint)
	r.Header.Set(constants.PrivatemodeVersionHeader, "v1.58.0")
	r.Header.Set(constants.PrivatemodeContentLengthTokensHeader, "1000")

	plainForwarder := &fakePlainForwarder{}
	f := New(plainForwarder, &fakeSecretGetter{secret: secret})
	f.ForwardEncrypted(
		httptest.NewRecorder(), r,
		forwarder.NoRequestMutation,
		func(*http.Response) (forwarder.Response, error) { return nil, nil },
	)
	require.True(plainForwarder.called)

	// Run request mutator, as [forwarder.Forwarder] would
	err := plainForwarder.reqMutator(r)
	require.Error(err)
	require.Equal(http.StatusBadRequest, forwarder.StatusFromError(err))
}

// TestForwardEncryptedRejectedMediaLeak checks that request content rejected after decryption
// stays inside the TEE: the error reply is encrypted and neither it nor the log contains it.
func TestForwardEncryptedRejectedMediaLeak(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	// The plaintext the client encrypted: an audio data URL, which the media validator rejects.
	const secretAudio = "U0VDUkVULUFVRElPLUNPTlRFTlQ="
	body := `{"model":"gpt","messages":[{"role":"user","content":[` +
		`{"type":"audio_url","audio_url":{"url":"data:audio/wav;base64,` + secretAudio + `"}}]}]}`

	var upstreamCalled atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { upstreamCalled.Store(true) }))
	defer upstream.Close()

	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	plain := forwarder.New(upstream.Client(), strings.TrimPrefix(upstream.URL, "http://"), forwarder.SchemeHTTP, forwarder.UpstreamModel, log)

	secret := bytes.Repeat([]byte{0x01}, 32)
	r, client := buildEncryptedRequest(t, secret, body, constants.OpenAIChatCompletionsEndpoint)
	assert.NotContains(readAndRestore(t, r), secretAudio, "the request must be encrypted on the wire")

	w := httptest.NewRecorder()
	New(plain, &fakeSecretGetter{secret: secret}).ForwardEncrypted(
		w, r,
		openai.MediaContentValidator(log),
		func(*http.Response) (forwarder.Response, error) { return nil, nil },
	)

	require.False(upstreamCalled.Load(), "the validator must reject the request")
	assert.Equal(http.StatusBadRequest, w.Code)
	assert.NotContains(logs.String(), secretAudio, "rejected plaintext must not be logged")
	assert.NotContains(w.Body.String(), secretAudio,
		"rejected plaintext must not leave the TEE unencrypted (Content-Type %q)", w.Header().Get("Content-Type"))

	ds, err := client.DecryptResponse(w.Result(), constants.MaxEncryptedFrameSize)
	require.NoError(err, "the error reply must be encrypted")
	plainReply, err := io.ReadAll(ds.Body)
	require.NoError(err)
	assert.Contains(string(plainReply), "audio URLs are not allowed")
	assert.NotContains(string(plainReply), secretAudio)
}

func TestForwardEncryptedErrors(t *testing.T) {
	rejectErr := forwarder.NewError("", errors.New("rejected request"), http.StatusBadRequest)
	cases := map[string]struct {
		accept          string
		corruptBody     bool
		reject          bool
		upstreamDown    bool
		wantStatus      int
		wantEncrypted   bool
		wantContentType string
		wantBody        string
	}{
		"rejected after decryption": {
			reject:          true,
			wantStatus:      http.StatusBadRequest,
			wantEncrypted:   true,
			wantContentType: "application/json",
			wantBody:        `{"error":{"message":"forwarding request: mutating request: mutating request post-decryption: rejected request","type":""}}`,
		},
		"rejected after decryption, streaming": {
			accept:          "text/event-stream",
			reject:          true,
			wantStatus:      http.StatusBadRequest,
			wantEncrypted:   true,
			wantContentType: "text/event-stream",
			wantBody:        "event: error\ndata: {\"error\":{\"message\":\"forwarding request: mutating request: mutating request post-decryption: rejected request\",\"type\":\"\"}}\n\n",
		},
		"upstream unreachable after decryption": {
			upstreamDown:    true,
			wantStatus:      http.StatusBadGateway,
			wantEncrypted:   true,
			wantContentType: "application/json",
			wantBody:        `{"error":{"message":"connection to the model failed","type":"","code":"model_connection_failed"}}`,
		},
		"response mapping fails": {
			wantStatus:      http.StatusInternalServerError,
			wantEncrypted:   true,
			wantContentType: "application/json",
			wantBody:        `{"error":{"message":"mapping response: mapping response pre-encryption: unexpected upstream response","type":""}}`,
		},
		"decryption fails": {
			corruptBody:     true,
			wantStatus:      http.StatusBadRequest,
			wantContentType: "application/json",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
			defer upstream.Close()
			if tc.upstreamDown {
				upstream.Close()
			}
			log := slog.New(slog.DiscardHandler)
			plain := forwarder.New(upstream.Client(), strings.TrimPrefix(upstream.URL, "http://"), forwarder.SchemeHTTP, forwarder.UpstreamModel, log)

			secret := bytes.Repeat([]byte{0x01}, 32)
			r, client := buildEncryptedRequest(t, secret, `{"model":"gpt"}`, constants.OpenAIChatCompletionsEndpoint)
			if tc.accept != "" {
				r.Header.Set("Accept", tc.accept)
			}
			if tc.corruptBody {
				body := []byte(readAndRestore(t, r))
				body[len(body)-1] ^= 0xff
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
			postDecrypt := forwarder.NoRequestMutation
			if tc.reject {
				postDecrypt = func(*http.Request) error { return rejectErr }
			}

			w := httptest.NewRecorder()
			New(plain, &fakeSecretGetter{secret: secret}).ForwardEncrypted(
				w, r, postDecrypt,
				func(*http.Response) (forwarder.Response, error) {
					return nil, errors.New("unexpected upstream response")
				},
			)

			assert.Equal(tc.wantStatus, w.Code)
			if !tc.wantEncrypted {
				assert.Equal(tc.wantContentType, w.Header().Get("Content-Type"))
				assert.Contains(w.Body.String(), "decrypting request")
				return
			}
			resp := w.Result()
			ds, err := client.DecryptResponse(resp, constants.MaxEncryptedFrameSize)
			require.NoError(err)
			plainResp, err := io.ReadAll(ds.Body)
			require.NoError(err)
			require.NoError(ds.Body.Close())
			assert.Equal(tc.wantStatus, ds.StatusCode)
			assert.Equal(tc.wantContentType, ds.Header.Get("Content-Type"))
			assert.Equal(tc.wantBody, string(plainResp))
		})
	}
}

// readAndRestore returns the request body and puts it back for the next reader.
func readAndRestore(t *testing.T, r *http.Request) string {
	t.Helper()
	b, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	r.Body = io.NopCloser(bytes.NewReader(b))
	return string(b)
}

// buildEncryptedRequest builds an encrypted request together with the client exchange that can
// decrypt its response.
func buildEncryptedRequest(t *testing.T, secret []byte, body, endpoint string) (*http.Request, *encbody.ClientExchange) {
	t.Helper()
	client, err := encbody.InitializeClientExchange(secret)
	require.NoError(t, err)

	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(constants.PrivatemodeVersionHeader, constants.Version())
	r.Header.Set(constants.PrivatemodeSecretIDHeader, "some-id")
	require.NoError(t, mutators.ContentLengthTokensInjector(r))
	require.NoError(t, client.EncryptRequest(r, map[string]string{constants.PrivatemodeVersionHeader: constants.Version()}))

	return r, client
}

// responseBody extracts a body for [http.Response] from a [forwarder.Response].
func responseBody(t *testing.T, resp forwarder.Response) io.ReadCloser {
	t.Helper()
	switch r := resp.(type) {
	case *forwarder.UnaryResponse:
		return io.NopCloser(bytes.NewReader(r.Body))
	case *forwarder.StreamingResponse:
		return r.Body
	default:
		t.Fatalf("unexpected response type %T", resp)
		return nil
	}
}

type fakePlainForwarder struct {
	called     bool
	reqMutator forwarder.RequestMutator
	mapper     forwarder.ResponseMapper
}

func (f *fakePlainForwarder) Forward(
	_ http.ResponseWriter,
	_ *http.Request,
	rm forwarder.RequestMutator,
	mapper forwarder.ResponseMapper,
	_ ...forwarder.Opts,
) {
	f.called = true
	f.reqMutator = rm
	f.mapper = mapper
}

type fakeSecretGetter struct {
	secret    []byte
	secretErr error
}

func (f *fakeSecretGetter) Get(context.Context, string) ([]byte, error) {
	return f.secret, f.secretErr
}
