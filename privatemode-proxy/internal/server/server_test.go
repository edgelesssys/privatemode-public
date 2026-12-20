// Copyright (c) Edgeless Systems GmbH
// SPDX-License-Identifier: MIT
package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/edgelesssys/continuum/internal/oss/anthropic"
	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/edgelesssys/continuum/internal/oss/encbody"
	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/edgelesssys/continuum/internal/oss/model"
	"github.com/edgelesssys/continuum/internal/oss/ocspheader"
	"github.com/edgelesssys/continuum/internal/oss/openai"
	"github.com/edgelesssys/continuum/internal/oss/persist"
	"github.com/edgelesssys/continuum/internal/oss/requestid"
	"github.com/edgelesssys/continuum/internal/oss/secretmanager"
	"github.com/edgelesssys/continuum/privatemode-proxy/internal/server/stub"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAPIKey           string = "testkey"
	defaultClientVersion string = "v1.999.0" // greater than any test case
)

func TestReadinessBypassesBodyLimit(t *testing.T) {
	// No secret manager or forwarder: probes must not reach either dependency.
	s := &Server{log: slog.Default()}
	handler := s.GetHandler()
	for path, method := range map[string]string{"/readyz": http.MethodGet, constants.OpenAIChatCompletionsEndpoint: http.MethodPost} {
		req := httptest.NewRequestWithContext(t.Context(), method, path, nil)
		req.ContentLength = int64(constants.MaxFileSizeBytes) + 1
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		if path == "/readyz" {
			assert.Equal(t, http.StatusNoContent, resp.Code)
		} else {
			assert.Equal(t, http.StatusRequestEntityTooLarge, resp.Code)
		}
	}
}

func TestHostedProxyRejectsBeforeUpload(t *testing.T) {
	var checks atomic.Int32
	var resetDone atomic.Bool
	dropConn := func(w http.ResponseWriter, linger int) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		assert.NoError(t, conn.(*net.TCPConn).SetLinger(linger))
		assert.NoError(t, conn.Close())
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checks.Add(1)
		assert.Equal(t, constants.APIKeyCheckEndpoint, r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Zero(t, r.ContentLength)
		assert.Empty(t, r.TransferEncoding)
		assert.Empty(t, r.Header.Get("X-Client-Header"))
		assert.Regexp(t, "^proxy_[0-9a-f-]{36}$", r.Header.Get(requestid.UserHeader))
		switch r.Header.Get("Authorization") {
		case "Bearer invalid":
			w.WriteHeader(http.StatusUnauthorized)
		case "Bearer reset-once":
			if !resetDone.Swap(true) {
				dropConn(w, 0) // RST
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
		case "Bearer close-always":
			dropConn(w, -1) // FIN
		case "Bearer unavailable":
			w.WriteHeader(http.StatusBadGateway)
		default:
			t.Errorf("unexpected API key check: %q", r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer api.Close()
	sut := New(api.Client(), nil, Opts{
		APIEndpoint:           api.Listener.Addr().String(),
		ProtocolScheme:        forwarder.SchemeHTTP,
		CheckAPIKeyBeforeBody: true,
	}, slog.New(slog.DiscardHandler))
	proxy := httptest.NewServer(sut.GetHandler())
	defer proxy.Close()

	testCases := map[string]struct {
		authorization  string
		path           string
		expectedStatus int
		expectedChecks int32
	}{
		"missing key": {
			authorization:  "",
			path:           constants.OpenAIChatCompletionsEndpoint,
			expectedStatus: http.StatusUnauthorized,
			expectedChecks: 0,
		},
		"not a Bearer key": {
			authorization:  "Basic invalid",
			path:           constants.AnthropicMessagesEndpoint,
			expectedStatus: http.StatusUnauthorized,
			expectedChecks: 0,
		},
		"invalid key": {
			authorization:  "Bearer invalid",
			path:           constants.OpenAITranscriptionsEndpoint,
			expectedStatus: http.StatusUnauthorized,
			expectedChecks: 1,
		},
		"gateway error": {
			authorization:  "Bearer unavailable",
			path:           constants.UnstructuredEndpoint + constants.UnstructuredGeneralEndpoint,
			expectedStatus: http.StatusServiceUnavailable,
			expectedChecks: 1,
		},
		"gateway resets the first connection": {
			authorization:  "Bearer reset-once",
			path:           constants.OpenAIEmbeddingsEndpoint,
			expectedStatus: http.StatusUnauthorized,
			expectedChecks: 2,
		},
		"gateway closes every connection": {
			authorization:  "Bearer close-always",
			path:           constants.OpenAILegacyCompletionsEndpoint,
			expectedStatus: http.StatusServiceUnavailable,
			expectedChecks: 2,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			before := checks.Load()
			conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(t.Context(), "tcp", proxy.Listener.Addr().String())
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
			// Send headers on a persistent connection without Expect: 100-continue or any body bytes.
			_, err = fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: proxy\r\nContent-Length: 1024\r\nAuthorization: %s\r\nX-Client-Header: omitted\r\n\r\n",
				tc.path, tc.authorization)
			require.NoError(t, err)
			reader := bufio.NewReader(conn)
			resp, err := http.ReadResponse(reader, nil)
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Equal(t, tc.expectedStatus, resp.StatusCode)
			assert.True(t, resp.Close)
			_, err = io.Copy(io.Discard, resp.Body)
			require.NoError(t, err)
			_, err = reader.ReadByte()
			require.ErrorIs(t, err, io.EOF)
			assert.Equal(t, tc.expectedChecks, checks.Load()-before)
		})
	}
}

func TestHostedProxyRejectsStalledUpload(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer api.Close()
	sut := New(api.Client(), nil, Opts{
		APIEndpoint:           api.Listener.Addr().String(),
		ProtocolScheme:        forwarder.SchemeHTTP,
		CheckAPIKeyBeforeBody: true,
	}, slog.New(slog.DiscardHandler))

	for name, http2 := range map[string]bool{"HTTP/1.1 chunked": false, "HTTP/2": true} {
		t.Run(name, func(t *testing.T) {
			proxy := httptest.NewUnstartedServer(sut.GetHandler())
			proxy.EnableHTTP2 = http2
			proxy.StartTLS()
			defer proxy.Close()

			// Send part of a body of unknown length, then stall.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			body, upload := io.Pipe()
			defer upload.Close()
			// The HTTP/1.1 client waits for a blocked body read even after its context ends.
			context.AfterFunc(ctx, func() { _ = upload.CloseWithError(ctx.Err()) })
			go func() { _, _ = upload.Write([]byte("partial")) }()

			req, err := http.NewRequestWithContext(ctx, http.MethodPost, proxy.URL+constants.OpenAIChatCompletionsEndpoint, body)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer invalid")
			resp, err := proxy.Client().Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()

			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
			if http2 {
				assert.Equal(t, 2, resp.ProtoMajor)
			} else {
				assert.Equal(t, 1, resp.ProtoMajor)
				assert.True(t, resp.Close)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAPIKeyCheckUnanswered(t *testing.T) {
	hang := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(time.Minute):
			return nil, io.EOF
		}
	})
	testCases := map[string]struct {
		disconnectAfter  time.Duration
		expectedStatus   int
		expectedErrorLog bool
	}{
		"client disconnects": {
			disconnectAfter: time.Second,
			expectedStatus:  forwarder.StatusClientClosedRequest,
		},
		"gateway hangs": {
			disconnectAfter:  time.Hour,
			expectedStatus:   http.StatusServiceUnavailable,
			expectedErrorLog: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				defer time.AfterFunc(tc.disconnectAfter, cancel).Stop()
				var logs bytes.Buffer
				sut := New(&http.Client{Transport: hang}, nil, Opts{
					APIEndpoint:           "api",
					ProtocolScheme:        forwarder.SchemeHTTP,
					CheckAPIKeyBeforeBody: true,
				}, slog.New(slog.NewTextHandler(&logs, nil)))

				req := httptest.NewRequestWithContext(ctx, http.MethodPost, constants.OpenAIChatCompletionsEndpoint, http.NoBody)
				req.Header.Set("Authorization", "Bearer key")
				resp := httptest.NewRecorder()
				start := time.Now()
				sut.GetHandler().ServeHTTP(resp, req)

				assert.Equal(t, tc.expectedStatus, resp.Code)
				assert.Less(t, time.Since(start), 10*time.Second)
				assert.Equal(t, tc.expectedErrorLog, strings.Contains(logs.String(), "level=ERROR"))
			})
		})
	}
}

func TestChatCompletionsPromptEncryption(t *testing.T) {
	testCases := map[string]struct {
		clientVersion    string
		apiKeyFallback   APIKeyFallback
		checkAPIKey      bool
		prompt           any
		requestCacheSalt string
		proxyCacheSalt   string
		deriveCacheSalt  bool
		derivedCacheSalt string
		backendAPIKey    string
		expectStatusCode int
		expectedHeaders  map[string]string
		expectedBody     string
		requestMutator   func(*http.Request)
	}{
		// Default API-key fallback (never) and cache-salt behavior.
		"with disabled API key fallback and request API key": {
			checkAPIKey:      true,
			expectStatusCode: http.StatusOK,
			prompt:           "Hello",
			requestMutator: func(req *http.Request) {
				req.Header.Set("Authorization", fmt.Sprintf("Bearer %s", testAPIKey))
			},
		},
		"without cache salt key": {
			expectStatusCode: http.StatusOK,
			prompt:           "Hello",
		},
		"with valid request cache salt": {
			expectStatusCode: http.StatusOK,
			prompt:           "Hello",
			requestCacheSalt: "r1234567890123456789012345678912",
		},
		"with custom proxy cache salt": {
			expectStatusCode: http.StatusOK,
			prompt:           "Hello",
			proxyCacheSalt:   "p1234567890123456789012345678912",
		},
		"with custom proxy and request cache salt": {
			expectStatusCode: http.StatusOK,
			prompt:           "Hello",
			proxyCacheSalt:   "p1234567890123456789012345678912",
			requestCacheSalt: "r1234567890123456789012345678912",
		},
		"derive from request key with fallback disabled": {
			deriveCacheSalt:  true,
			backendAPIKey:    "otherkey",
			derivedCacheSalt: "d005b30034cb443d537ad9d76bf7272b340776525a5610e20d3bed4412c3df8e",
			prompt:           "Hello",
			expectStatusCode: http.StatusOK,
			requestMutator:   func(req *http.Request) { req.Header.Set("Authorization", "Bearer otherkey") },
		},
		"request salt overrides derived and configured salts": {
			deriveCacheSalt:  true,
			proxyCacheSalt:   "p1234567890123456789012345678912",
			requestCacheSalt: "r1234567890123456789012345678912",
			prompt:           "Hello",
			expectStatusCode: http.StatusOK,
		},
		"configured salt overrides derivation": {
			deriveCacheSalt:  true,
			proxyCacheSalt:   "p1234567890123456789012345678912",
			prompt:           "Hello",
			expectStatusCode: http.StatusOK,
		},
		// Explicit API-key fallback modes.
		"with privatemode-proxy API key": {
			apiKeyFallback:   APIKeyFallbackAlways,
			prompt:           "Hello",
			expectStatusCode: http.StatusOK,
			requestMutator:   func(req *http.Request) { req.Header.Del("Authorization") },
		},
		"derive from configured key overriding incoming key": {
			apiKeyFallback:   APIKeyFallbackAlways,
			deriveCacheSalt:  true,
			derivedCacheSalt: "4d670e9654dcf0b8d178e28657c282d8d1fb9f2193c48038df0b9a50ef84e6a6",
			prompt:           "Hello",
			expectStatusCode: http.StatusOK,
			requestMutator:   func(req *http.Request) { req.Header.Set("Authorization", "Bearer otherkey") },
		},
		"derive from configured key replacing placeholder": {
			apiKeyFallback:   APIKeyFallbackIfPlaceholder,
			checkAPIKey:      true,
			deriveCacheSalt:  true,
			derivedCacheSalt: "4d670e9654dcf0b8d178e28657c282d8d1fb9f2193c48038df0b9a50ef84e6a6",
			prompt:           "Hello",
			expectStatusCode: http.StatusOK,
			requestMutator:   func(req *http.Request) { req.Header.Set("Authorization", "Bearer placeholder") },
		},
		"derive from request key preserved by placeholder fallback": {
			apiKeyFallback:   APIKeyFallbackIfPlaceholder,
			deriveCacheSalt:  true,
			backendAPIKey:    "otherkey",
			derivedCacheSalt: "d005b30034cb443d537ad9d76bf7272b340776525a5610e20d3bed4412c3df8e",
			prompt:           "Hello",
			expectStatusCode: http.StatusOK,
			requestMutator:   func(req *http.Request) { req.Header.Set("Authorization", "Bearer otherkey") },
		},
		// Missing or invalid credentials and invalid cache salts.
		"missing request key reaches backend authentication": {
			deriveCacheSalt:  true,
			prompt:           "Hello",
			expectStatusCode: http.StatusUnauthorized,
			expectedBody:     makeErrorMsg("no auth found: expected Authorization header with 'Bearer <auth>'"),
			requestMutator:   func(req *http.Request) { req.Header.Del("Authorization") },
		},
		"explicit salt skips derivation without request key": {
			deriveCacheSalt:  true,
			requestCacheSalt: "r1234567890123456789012345678912",
			prompt:           "Hello",
			expectStatusCode: http.StatusUnauthorized,
			expectedBody:     makeErrorMsg("no auth found: expected Authorization header with 'Bearer <auth>'"),
			requestMutator:   func(req *http.Request) { req.Header.Del("Authorization") },
		},
		"invalid explicit salt is not replaced by derivation": {
			deriveCacheSalt:  true,
			requestCacheSalt: "short",
			prompt:           "Hello",
			expectStatusCode: http.StatusBadRequest,
			expectedBody:     "cache_salt must be at least 32 characters long",
		},
		"empty request key reaches backend authentication": {
			deriveCacheSalt:  true,
			prompt:           "Hello",
			expectStatusCode: http.StatusUnauthorized,
			expectedBody:     makeErrorMsg("invalid API key: invalid API key"),
			requestMutator:   func(req *http.Request) { req.Header.Set("Authorization", "Bearer ") },
		},
		"with wrong request API key": {
			expectStatusCode: http.StatusUnauthorized,
			prompt:           "Hello",
			expectedBody:     makeErrorMsg("invalid API key: invalid API key"),
			requestMutator:   func(req *http.Request) { req.Header.Set("Authorization", "Bearer wrongkey") },
		},
		"with disabled API key fallback and no request API key": {
			expectStatusCode: http.StatusUnauthorized,
			prompt:           "Hello",
			expectedBody:     makeErrorMsg("no auth found: expected Authorization header with 'Bearer <auth>'"),
			requestMutator:   func(req *http.Request) { req.Header.Del("Authorization") },
		},
		"with invalid request cache salt": {
			expectStatusCode: http.StatusBadRequest,
			prompt:           "Hello",
			requestCacheSalt: "too short",
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			// Arrange server
			secret := secretmanager.Secret{
				ID:   "123",
				Data: bytes.Repeat([]byte{0x42}, 32),
			}
			if tc.clientVersion == "" {
				tc.clientVersion = defaultClientVersion
			}
			if tc.backendAPIKey == "" {
				tc.backendAPIKey = testAPIKey
			}
			stubAuthBackendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				token := r.Header.Get("Authorization")
				if token == "" {
					forwarder.HTTPError(w, r, http.StatusUnauthorized, "no auth found: expected Authorization header with 'Bearer <auth>'")
					return
				}
				if token != fmt.Sprintf("Bearer %s", tc.backendAPIKey) {
					forwarder.HTTPError(w, r, http.StatusUnauthorized, "invalid API key: invalid API key")
					return
				}
				if r.URL.Path == constants.APIKeyCheckEndpoint {
					w.WriteHeader(http.StatusNoContent)
					return
				}

				// test set headers
				appHeader := r.Header.Get(constants.PrivatemodeClientHeader)
				assert.Equal(constants.PrivatemodeClientProxy, appHeader)
				assert.Equal(runtime.GOOS, r.Header.Get(constants.PrivatemodeOSHeader))
				assert.Equal(runtime.GOARCH, r.Header.Get(constants.PrivatemodeArchitectureHeader))

				// must override the version here as the proxy always sets 0.0.0
				r.Header.Set(constants.PrivatemodeVersionHeader, tc.clientVersion)

				stub.EchoHandler(secret.Map(), slog.Default()).ServeHTTP(w, r)
			}))
			defer stubAuthBackendServer.Close()

			sut := New(stubAuthBackendServer.Client(), &stubSecretManager{secrets: []secretmanager.Secret{secret}}, Opts{
				APIEndpoint:               stubAuthBackendServer.Listener.Addr().String(),
				ProtocolScheme:            forwarder.SchemeHTTP,
				APIKey:                    testAPIKey,
				APIKeyFallback:            tc.apiKeyFallback,
				PromptCacheSalt:           tc.proxyCacheSalt,
				PromptCacheSaltFromAPIKey: tc.deriveCacheSalt,
				ClientID:                  constants.PrivatemodeClientProxy,
				CheckAPIKeyBeforeBody:     tc.checkAPIKey,
			}, slog.Default())

			// Act
			req := prepareChatRequest(t.Context(), require, &tc.prompt, nil, tc.requestCacheSalt)
			if tc.requestMutator != nil {
				tc.requestMutator(req)
			}
			resp := httptest.NewRecorder()
			sut.GetHandler().ServeHTTP(resp, req)

			if !assert.Equal(tc.expectStatusCode, resp.Code) {
				t.Logf("Body: %s", resp.Body.String())
			}
			if resp.Code == http.StatusOK {
				var res openai.ChatResponse
				require.NoError(json.NewDecoder(resp.Body).Decode(&res))
				require.Len(res.Choices, 1)
				assert.Equal(fmt.Sprintf("Echo: %v", tc.prompt), res.Choices[0].Message.Content)

				// cache salt should never be empty
				cacheSaltHeader := resp.Header().Get("Request-Cache-Salt")
				actualShardKey := resp.Header().Get("Request-Shard-Key")
				assert.NotEmpty(cacheSaltHeader)

				expectedCacheSalt := tc.proxyCacheSalt
				if expectedCacheSalt == "" {
					expectedCacheSalt = tc.derivedCacheSalt
				}

				// cache salt is actually used; request cache salt takes precedence
				if tc.requestCacheSalt != "" {
					expectedCacheSalt = tc.requestCacheSalt
				}

				if expectedCacheSalt != "" {
					// explicit cache salt is used; requires shard key
					assert.Equal(expectedCacheSalt, cacheSaltHeader)

					hash := sha256.Sum256([]byte(expectedCacheSalt))
					expectedShardKey := hex.EncodeToString(hash[:8])
					assert.Equal(expectedShardKey, actualShardKey)
				} else {
					// random cache salt
					assert.NotEmpty(cacheSaltHeader)

					// no shard key if random salt
					assert.Empty(actualShardKey)
				}
			}
			if tc.expectedBody != "" {
				body, err := io.ReadAll(resp.Body)
				require.NoError(err)
				assert.Contains(string(body), tc.expectedBody)
			}

			for key, value := range tc.expectedHeaders {
				assert.Equal(value, resp.Header().Get(key))
			}
		})
	}
}

func TestPromptCacheWithoutRequestAPIKey(t *testing.T) {
	for _, authorization := range []string{"", "Bearer ", "Basic credentials"} {
		t.Run(authorization, func(t *testing.T) {
			require := require.New(t)
			secret := secretmanager.Secret{ID: "123", Data: bytes.Repeat([]byte{0x42}, 32)}
			// Accept requests without API-key authentication to inspect their encrypted salts.
			backend := httptest.NewServer(stub.EchoHandler(secret.Map(), slog.Default()))
			defer backend.Close()
			sut := newTestServer(secret, backend.Listener.Addr().String(), "")
			sut.apiKeyFallback = APIKeyFallbackNever
			sut.promptCacheSaltFromAPIKey = true
			var previousSalt string
			for range 2 {
				req := prepareChatRequest(t.Context(), require, "Hello", nil, "")
				req.Header.Set("Authorization", authorization)
				resp := httptest.NewRecorder()
				sut.GetHandler().ServeHTTP(resp, req)
				require.Equal(http.StatusOK, resp.Code, resp.Body.String())
				salt := resp.Header().Get("Request-Cache-Salt")
				require.GreaterOrEqual(len(salt), 32)
				require.NotEqual(previousSalt, salt)
				require.Empty(resp.Header().Get("Request-Shard-Key"))
				previousSalt = salt
			}
		})
	}
}

func TestPromptCacheSaltReuse(t *testing.T) {
	const proxySalt = "proxy0123456789012345678901234567"
	const requestSalt = "request01234567890123456789012345"
	for _, tc := range []struct {
		name        string
		proxySalt   string
		requestSalt string
		wantSalt    string
	}{
		{name: "shared", proxySalt: proxySalt, wantSalt: proxySalt},
		{name: "shared with override", proxySalt: proxySalt, requestSalt: requestSalt, wantSalt: requestSalt},
		{name: "disabled"},
		{name: "disabled with override", requestSalt: requestSalt, wantSalt: requestSalt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			secret := secretmanager.Secret{ID: "123", Data: bytes.Repeat([]byte{0x42}, 32)}
			backend := httptest.NewServer(stub.EchoHandler(secret.Map(), slog.Default()))
			defer backend.Close()
			sut := newTestServer(secret, backend.Listener.Addr().String(), tc.proxySalt)
			var previousSalt string
			for range 2 {
				req := prepareChatRequest(t.Context(), require, "Hello", nil, tc.requestSalt)
				resp := httptest.NewRecorder()
				sut.GetHandler().ServeHTTP(resp, req)
				require.Equal(http.StatusOK, resp.Code, resp.Body.String())
				salt := resp.Header().Get("Request-Cache-Salt")
				require.GreaterOrEqual(len(salt), 32)
				if tc.wantSalt == "" {
					require.NotEqual(previousSalt, salt)
					require.Empty(resp.Header().Get("Request-Shard-Key"))
				} else {
					require.Equal(tc.wantSalt, salt)
					hash := sha256.Sum256([]byte(tc.wantSalt))
					require.Equal(hex.EncodeToString(hash[:8]), resp.Header().Get("Request-Shard-Key"))
				}
				previousSalt = salt
			}
		})
	}
}

func TestInvalidSecretRetry(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	secretInvalid := secretmanager.Secret{
		ID:             "123",
		Data:           bytes.Repeat([]byte{0x42}, 32),
		ManifestDigest: "old-digest",
	}
	secretValid := secretmanager.Secret{
		ID:             "456",
		Data:           bytes.Repeat([]byte{0x43}, 32),
		ManifestDigest: "new-digest",
	}

	// setup a server with secretValid and check that there are two requests
	// - the first fails due to the invalid secret
	// - the second succeeds with the valid secret
	var capturedHeaders []http.Header
	stubAuthBackendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedHeaders = append(capturedHeaders, r.Header.Clone())
		assert.Empty(r.Header.Get(constants.PrivatemodeNvidiaOCSPPolicyHeader))
		assert.Empty(r.Header.Get(constants.PrivatemodeNvidiaOCSPPolicyMACHeader))
		clone, err := persist.CloneRequestUnlimited(r)
		if !assert.NoError(err) {
			return
		}
		secret := secretInvalid
		if r.Header.Get(constants.PrivatemodeSecretIDHeader) == secretValid.ID {
			secret = secretValid
		}
		exchange, err := encbody.InitializeServerExchange(secret.Data, clone)
		if !assert.NoError(err) {
			return
		}
		headers, err := exchange.DecryptRequest(clone)
		if !assert.NoError(err) {
			return
		}
		assert.Equal(constants.Version(), headers[constants.PrivatemodeVersionHeader])
		policy, err := ocspheader.Unmarshal(headers[constants.PrivatemodeNvidiaOCSPPolicyHeader])
		if !assert.NoError(err) {
			return
		}
		assert.ElementsMatch([]ocspheader.AllowStatus{ocspheader.AllowStatusGood, ocspheader.AllowStatusUnknown, ocspheader.AllowStatusRevoked}, policy.AllowedStatuses)
		token := r.Header.Get("Authorization")
		if token == "" {
			forwarder.HTTPError(w, r, http.StatusUnauthorized, "no auth found: expected Authorization header with 'Bearer <auth>'")
			return
		}
		if token != fmt.Sprintf("Bearer %s", testAPIKey) {
			forwarder.HTTPError(w, r, http.StatusUnauthorized, "invalid API key: invalid API key")
			return
		}

		w.Header().Set(constants.PrivatemodeSecretIDHeader, "upstream-id")
		w.Header().Set(constants.PrivatemodeManifestDigestHeader, "upstream-digest")
		stub.EchoHandler(secretValid.Map(), slog.Default()).ServeHTTP(w, r)
	}))
	defer stubAuthBackendServer.Close()

	sut := Server{
		apiKey:                       testAPIKey,
		apiKeyFallback:               APIKeyFallbackAlways,
		defaultCacheSalt:             "",
		sm:                           &stubSecretManager{secrets: []secretmanager.Secret{secretInvalid, secretValid}},
		forwarder:                    forwarder.New(http.DefaultClient, stubAuthBackendServer.Listener.Addr().String(), forwarder.SchemeHTTP, forwarder.UpstreamAPI, slog.Default()),
		log:                          slog.Default(),
		nvidiaOCSPAllowUnknown:       true,
		nvidiaOCSPRevokedGracePeriod: 24 * time.Hour,
	}

	prompt := "Hello"
	req := prepareChatRequest(t.Context(), require, &prompt, nil, "")
	resp := httptest.NewRecorder()
	sut.GetHandler().ServeHTTP(resp, req)

	require.Equal(http.StatusOK, resp.Code)
	require.Len(capturedHeaders, 2)
	assert.Equal(secretValid.ID, resp.Result().Header.Get(constants.PrivatemodeSecretIDHeader))
	assert.Equal(secretValid.ManifestDigest, resp.Result().Header.Get(constants.PrivatemodeManifestDigestHeader))

	var res openai.ChatResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&res))
	require.Len(res.Choices, 1)
	assert.Equal("Echo: Hello", res.Choices[0].Message.Content)

	// the test runs with automatically generated cache salt, so the header is set
	// but no shard key is generated as caching is disabled
	assert.NotEmpty(resp.Header().Get("Request-Cache-Salt"))
	assert.Empty(resp.Header().Get("Request-Shard-Key"))

	// each attempt gets fresh dynamic headers: the secret ID reflects the rotated secret and the
	// request ID differs per attempt
	assert.Equal(secretInvalid.ID, capturedHeaders[0].Get(constants.PrivatemodeSecretIDHeader))
	assert.Equal(secretValid.ID, capturedHeaders[1].Get(constants.PrivatemodeSecretIDHeader))
	assert.NotEqual(
		capturedHeaders[0].Get(requestid.UserHeader),
		capturedHeaders[1].Get(requestid.UserHeader),
	)
}

func TestFailedRetryOmitsInferenceHeaders(t *testing.T) {
	secret := secretmanager.Secret{ID: "expired", Data: bytes.Repeat([]byte{0x42}, 32), ManifestDigest: "old-digest"}
	backend := httptest.NewServer(stub.EchoHandler(nil, slog.Default()))
	defer backend.Close()
	sut := newTestServer(secret, backend.Listener.Addr().String(), "")
	// The backend rejects the first secret. The replacement cannot initialize an exchange.
	sut.sm = &stubSecretManager{secrets: []secretmanager.Secret{secret, {ID: "replacement"}}}
	req := prepareChatRequest(t.Context(), require.New(t), "Hello", nil, "")
	resp := httptest.NewRecorder()
	sut.GetHandler().ServeHTTP(resp, req)
	require.Equal(t, http.StatusInternalServerError, resp.Code)
	require.Contains(t, resp.Body.String(), "initializing encrypted exchange")
	assert.Empty(t, resp.Result().Header.Values(constants.PrivatemodeSecretIDHeader))
	assert.Empty(t, resp.Result().Header.Values(constants.PrivatemodeManifestDigestHeader))
}

func TestStreamingInferenceHeaders(t *testing.T) {
	const events = "data: {\"choices\":[]}\n\ndata: [DONE]\n\n"
	secret := secretmanager.Secret{ID: "stream", Data: bytes.Repeat([]byte{0x42}, 32), ManifestDigest: "stream-digest"}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exchange, err := encbody.InitializeServerExchange(secret.Data, r)
		if !assert.NoError(t, err) {
			return
		}
		if _, err := exchange.DecryptRequest(r); !assert.NoError(t, err) {
			return
		}
		stream := &forwarder.StreamingResponse{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(bytes.NewBufferString(events))}
		if !assert.NoError(t, exchange.EncryptSSEResponse(stream, constants.MaxSSEEventBytes)) {
			return
		}
		defer stream.Body.Close()
		assert.NoError(t, forwarder.SendResponse(w, stream))
	}))
	defer backend.Close()
	sut := newTestServer(secret, backend.Listener.Addr().String(), "")
	req := prepareJSONRequest(t.Context(), require.New(t), constants.OpenAIChatCompletionsEndpoint, openai.ChatRequest{Model: "model", Stream: true})
	req.Header.Set("Accept", "text/event-stream")
	resp := httptest.NewRecorder()
	sut.GetHandler().ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code)
	assert.Equal(t, secret.ID, resp.Result().Header.Get(constants.PrivatemodeSecretIDHeader))
	assert.Equal(t, secret.ManifestDigest, resp.Result().Header.Get(constants.PrivatemodeManifestDigestHeader))
	assert.Equal(t, "text/event-stream", resp.Result().Header.Get("Content-Type"))
	assert.Equal(t, events, resp.Body.String())
}

// Error responses from outside the TCB are unencrypted and must reach the client with their headers.
func TestUnencryptedUpstreamErrorKeepsRetryAfter(t *testing.T) {
	testCases := map[string]struct {
		status int
	}{
		"rate limited": {status: http.StatusTooManyRequests},
		"no nodes":     {status: http.StatusServiceUnavailable},
		"overloaded":   {status: 529},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			stubBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "42")
				forwarder.HTTPError(w, r, tc.status, "rejected")
			}))
			defer stubBackend.Close()

			secret := secretmanager.Secret{ID: "123", Data: bytes.Repeat([]byte{0x42}, 32)}
			sut := newTestServer(secret, stubBackend.Listener.Addr().String(), "")

			prompt := "Hello"
			req := prepareChatRequest(t.Context(), require, &prompt, nil, "")
			resp := httptest.NewRecorder()
			sut.GetHandler().ServeHTTP(resp, req)

			assert.Equal(tc.status, resp.Code)
			assert.Equal("42", resp.Header().Get("Retry-After"))
		})
	}
}

// Error responses from the inference-proxy after decryption are encrypted and reach the client decrypted.
func TestEncryptedUpstreamErrorIsDecrypted(t *testing.T) {
	testCases := map[string]struct {
		accept string
	}{
		"json": {accept: "application/json"},
		"sse":  {accept: "text/event-stream"},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			secret := secretmanager.Secret{ID: "123", Data: bytes.Repeat([]byte{0x42}, 32)}
			var wantBody []byte
			stubBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				se, err := encbody.InitializeServerExchange(secret.Data, r)
				if !assert.NoError(err) {
					return
				}
				_, err = se.DecryptRequest(r)
				if !assert.NoError(err) {
					return
				}
				rec := httptest.NewRecorder()
				forwarder.HTTPError(rec, r, http.StatusBadRequest, "rejected request")
				wantBody = rec.Body.Bytes()
				resp := &forwarder.UnaryResponse{StatusCode: rec.Code, Header: rec.Header(), Body: wantBody}
				if !assert.NoError(se.EncryptUnaryResponse(resp)) {
					return
				}
				assert.NoError(forwarder.SendResponse(w, resp))
			}))
			defer stubBackend.Close()

			sut := newTestServer(secret, stubBackend.Listener.Addr().String(), "")

			prompt := "Hello"
			req := prepareChatRequest(t.Context(), require, &prompt, nil, "")
			req.Header.Set("Accept", tc.accept)
			resp := httptest.NewRecorder()
			sut.GetHandler().ServeHTTP(resp, req)

			assert.Equal(http.StatusBadRequest, resp.Code)
			assert.Equal(tc.accept, resp.Header().Get("Content-Type"))
			assert.Equal(string(wantBody), resp.Body.String())
		})
	}
}

func TestTools(t *testing.T) {
	strPtr := func(s string) *string { return &s }

	secret := secretmanager.Secret{
		ID:   "123",
		Data: bytes.Repeat([]byte{0x42}, 32),
	}

	stubAuthBackendServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stub.EchoHandler(secret.Map(), slog.Default()).ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		stubAuthBackendServer.Close()
	})

	testFunc1 := `{"type":"function","function":"func1"}`
	testFunc1Echo := `{"type":"function","function":"func1","test":"echo"}`
	testFunc2 := `{"type":"function","function":"func2"}`
	testFunc2Echo := `{"type":"function","function":"func2","test":"echo"}`

	testCases := map[string]struct {
		prompt            *string
		tools             []string
		expectedContent   string
		expectedToolCalls []string
	}{
		// rare edge cases
		"no prompt, no functions array": {
			prompt:            nil,
			tools:             nil,
			expectedContent:   "Echo: nil",
			expectedToolCalls: nil,
		},
		"empty prompt, no functions array": {
			prompt:            strPtr(""),
			tools:             nil,
			expectedContent:   "Echo: ",
			expectedToolCalls: nil,
		},
		"with prompt, empty functions array": {
			prompt:            strPtr("Hello with 0 tools"),
			tools:             []string{},
			expectedContent:   "Echo: Hello with 0 tools",
			expectedToolCalls: nil,
		},
		// test returning the tool call back to the server (usually the message before tool response)
		"no prompt, one function": {
			prompt:            nil,
			tools:             []string{testFunc1},
			expectedContent:   "Echo: nil",
			expectedToolCalls: []string{testFunc1Echo},
		},
		// default case
		"with prompt, one function": {
			prompt:            strPtr("Hello with tools"),
			tools:             []string{testFunc1},
			expectedContent:   "Echo: Hello with tools",
			expectedToolCalls: []string{testFunc1Echo},
		},
		// test multiple tools
		"with prompt, two functions": {
			prompt:            strPtr("Hello with two tools"),
			tools:             []string{testFunc1, testFunc2},
			expectedContent:   "Echo: Hello with two tools",
			expectedToolCalls: []string{testFunc1Echo, testFunc2Echo},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			sut := newTestServer(secret, stubAuthBackendServer.Listener.Addr().String(), "")

			var tools []any
			for _, tool := range tc.tools {
				tools = append(tools, json.RawMessage(tool))
			}

			req := prepareChatRequest(t.Context(), require, tc.prompt, tools, "")
			resp := httptest.NewRecorder()
			sut.GetHandler().ServeHTTP(resp, req)
			require.Equal(http.StatusOK, resp.Code)

			// Decode response
			var res openai.ChatResponse
			require.NoError(json.NewDecoder(resp.Body).Decode(&res))
			require.Len(res.Choices, 1)

			// "Echo: <prompt>"
			msgContent := res.Choices[0].Message.Content
			assert.Equal(tc.expectedContent, msgContent)

			// Check the tool calls
			toolCalls := res.Choices[0].Message.ToolCalls
			if tc.expectedToolCalls == nil {
				// No tool calls
				require.Nil(toolCalls)
			} else {
				// One call per tool
				require.NotNil(toolCalls)
				require.Len(toolCalls, len(tc.expectedToolCalls))

				for i, call := range toolCalls {
					// Compare ignoring field ordering
					expected := tc.expectedToolCalls[i]
					assert.JSONEq(expected, call.(string))
				}
			}
		})
	}
}

func TestUnstructuredEncrypted(t *testing.T) {
	secret := secretmanager.Secret{
		ID:             "456",
		Data:           bytes.Repeat([]byte{0x24}, 32),
		ManifestDigest: "attested-digest",
	}

	formDataHandler := func(r *http.Request) (map[string]string, error) {
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			return nil, fmt.Errorf("parse form: %w", err)
		}

		fieldVal := r.FormValue("testField")

		file, _, err := r.FormFile("testContent")
		if err != nil {
			return nil, fmt.Errorf("reading file: %w", err)
		}
		defer file.Close()

		content, err := io.ReadAll(file)
		if err != nil {
			return nil, fmt.Errorf("reading file content: %w", err)
		}

		return map[string]string{
			"testField":   fieldVal,
			"testContent": string(content),
		}, nil
	}

	jsonHandler := func(r *http.Request) (map[string]string, error) {
		var body struct {
			TestField   string `json:"testField"`
			TestContent string `json:"testContent"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, fmt.Errorf("decode json: %w", err)
		}
		return map[string]string{
			"testField":   body.TestField,
			"testContent": body.TestContent,
		}, nil
	}

	testCases := map[string]struct {
		buildBody func(t *testing.T) (*bytes.Buffer, string)
		handler   func(r *http.Request) (map[string]string, error)
	}{
		"MultipartForm": {
			buildBody: func(t *testing.T) (*bytes.Buffer, string) {
				var buf bytes.Buffer
				writer := multipart.NewWriter(&buf)
				require.NoError(t, writer.WriteField("testField", "test field"))
				part, err := writer.CreateFormFile("testContent", "test.txt")
				require.NoError(t, err)
				_, err = part.Write([]byte("some content"))
				require.NoError(t, err)
				require.NoError(t, writer.Close())
				return &buf, writer.FormDataContentType()
			},
			handler: formDataHandler,
		},
		"JSON": {
			buildBody: func(t *testing.T) (*bytes.Buffer, string) {
				payload := map[string]string{
					"testField":   "test field",
					"testContent": "some content",
				}
				var buf bytes.Buffer
				require.NoError(t, json.NewEncoder(&buf).Encode(payload))
				return &buf, "application/json"
			},
			handler: jsonHandler,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			stub := fullEncryptionStubServer(secret, func(r *http.Request) (map[string]string, error) {
				assert.Equal(t, "0", r.Header.Get(constants.PrivatemodeContentLengthTokensHeader))
				return tc.handler(r)
			})
			t.Cleanup(func() { stub.Close() })

			sut := newTestServer(secret, stub.Listener.Addr().String(), "")

			body, contentType := tc.buildBody(t)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, constants.UnstructuredEndpoint+constants.UnstructuredGeneralEndpoint, body)
			req.Header.Set("Content-Type", contentType)
			req.Header.Set(constants.PrivatemodeContentLengthTokensHeader, "9999")

			resp := httptest.NewRecorder()
			sut.GetHandler().ServeHTTP(resp, req)
			require.Equal(t, http.StatusOK, resp.Code)
			assert.Equal(t, secret.ID, resp.Result().Header.Get(constants.PrivatemodeSecretIDHeader))
			assert.Equal(t, secret.ManifestDigest, resp.Result().Header.Get(constants.PrivatemodeManifestDigestHeader))

			var jsonResp map[string]string
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&jsonResp))

			assert.Equal(t, "test field", jsonResp["testField"])
			assert.Equal(t, "some content", jsonResp["testContent"])
		})
	}
}

func TestOCSPPolicyHeaders(t *testing.T) {
	for name, tc := range map[string]struct {
		allowUnknown bool
		gracePeriod  time.Duration
		statuses     []ocspheader.AllowStatus
	}{
		"good only":        {statuses: []ocspheader.AllowStatus{ocspheader.AllowStatusGood}},
		"unknown":          {allowUnknown: true, statuses: []ocspheader.AllowStatus{ocspheader.AllowStatusGood, ocspheader.AllowStatusUnknown}},
		"revocation grace": {gracePeriod: 24 * time.Hour, statuses: []ocspheader.AllowStatus{ocspheader.AllowStatusGood, ocspheader.AllowStatusRevoked}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Server{nvidiaOCSPAllowUnknown: tc.allowUnknown, nvidiaOCSPRevokedGracePeriod: tc.gracePeriod}
			before := time.Now().Add(-tc.gracePeriod).Truncate(time.Second)
			headers, err := s.ocspPolicyHeaders()
			require.NoError(t, err)
			policy, err := ocspheader.Unmarshal(headers[constants.PrivatemodeNvidiaOCSPPolicyHeader])
			require.NoError(t, err)
			assert.Equal(t, tc.statuses, policy.AllowedStatuses)
			assert.False(t, policy.RevokedNbf.Before(before))
			assert.False(t, policy.RevokedNbf.After(time.Now().Add(-tc.gracePeriod)))
		})
	}
}

func TestInferenceHeaders(t *testing.T) {
	// Random string to check verbatim inclusion in header
	randomModel := "Cu1pS7yT"

	testCases := map[string]struct {
		buildRequest  func(t *testing.T, require *require.Assertions) *http.Request
		expectedModel string
		expectedUsage string
	}{
		"chat completions": {
			expectedUsage: "8",
			buildRequest: func(t *testing.T, require *require.Assertions) *http.Request {
				return prepareJSONRequest(t.Context(), require, constants.OpenAIChatCompletionsEndpoint, openai.ChatRequest{
					Model: randomModel,
					Messages: []openai.Message{
						{
							Role:    "user",
							Content: "Hello",
						},
					},
				})
			},
			expectedModel: randomModel,
		},
		"legacy (chat) completions": {
			expectedUsage: "8",
			buildRequest: func(t *testing.T, require *require.Assertions) *http.Request {
				return prepareJSONRequest(t.Context(), require, constants.OpenAILegacyCompletionsEndpoint, openai.ChatRequest{
					Model: randomModel,
					Messages: []openai.Message{
						{
							Role:    "user",
							Content: "Hello",
						},
					},
				})
			},
			expectedModel: randomModel,
		},
		"embeddings": {
			expectedUsage: "2",
			buildRequest: func(t *testing.T, require *require.Assertions) *http.Request {
				return prepareJSONRequest(t.Context(), require, constants.OpenAIEmbeddingsEndpoint, openai.EmbeddingsRequest{
					Model: randomModel,
					Input: []string{"Hello"},
				})
			},
			expectedModel: randomModel,
		},
		"transcriptions": {
			expectedUsage: "12900",
			buildRequest: func(t *testing.T, require *require.Assertions) *http.Request {
				return prepareMultiPartRequest(t.Context(), require, constants.OpenAITranscriptionsEndpoint, func(writer *multipart.Writer) error {
					if err := writer.WriteField("model", model.OpenAIWhisperLargeV3); err != nil {
						return err
					}

					part, err := writer.CreateFormFile("file", "audio.mp3")
					if err != nil {
						return err
					}
					// A full MiB of audio plus multipart metadata rounds up to 129 seconds, or 12900 Whisper tokens.
					fakeMP3 := make([]byte, 1024*1024)
					copy(fakeMP3, []byte{0x49, 0x44, 0x33, 0x03, 0x00, 0x00})
					if _, err := part.Write(fakeMP3); err != nil {
						return err
					}

					return nil
				})
			},
			expectedModel: model.OpenAIWhisperLargeV3,
		},
		"anthropic messages": {
			expectedUsage: "8",
			buildRequest: func(t *testing.T, require *require.Assertions) *http.Request {
				return prepareJSONRequest(t.Context(), require, constants.AnthropicMessagesEndpoint, anthropic.MessagesRequest{
					Model: randomModel,
					Messages: []anthropic.Message{
						{
							Role:    "user",
							Content: "Hello",
						},
					},
				})
			},
			expectedModel: randomModel,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			secret := secretmanager.Secret{
				ID:   "123",
				Data: bytes.Repeat([]byte{0x42}, 32),
			}

			stubBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(tc.expectedModel, r.Header.Get(constants.PrivatemodeTargetModel))
				assert.Equal(tc.expectedUsage, r.Header.Get(constants.PrivatemodeContentLengthTokensHeader))

				assert.Empty(r.Header.Get(constants.PrivatemodeNvidiaOCSPPolicyHeader))
				assert.Empty(r.Header.Get(constants.PrivatemodeNvidiaOCSPPolicyMACHeader))
				assert.Equal(secret.ID, r.Header.Get(constants.PrivatemodeSecretIDHeader))
				assert.Contains(r.Header.Get(requestid.UserHeader), "proxy_")
				se, err := encbody.InitializeServerExchange(secret.Data, r)
				if !assert.NoError(err) {
					return
				}
				headers, err := se.DecryptRequest(r)
				if !assert.NoError(err) {
					return
				}
				assert.Equal(constants.Version(), headers[constants.PrivatemodeVersionHeader])
				policy, err := ocspheader.Unmarshal(headers[constants.PrivatemodeNvidiaOCSPPolicyHeader])
				if !assert.NoError(err) {
					return
				}
				assert.ElementsMatch([]ocspheader.AllowStatus{ocspheader.AllowStatusGood, ocspheader.AllowStatusUnknown, ocspheader.AllowStatusRevoked}, policy.AllowedStatuses)
				resp := &forwarder.UnaryResponse{Header: http.Header{"Content-Type": []string{"application/json"}}, Body: []byte(`{}`)}
				if !assert.NoError(se.EncryptUnaryResponse(resp)) {
					return
				}
				maps.Copy(w.Header(), resp.Header)
				_, err = w.Write(resp.Body)
				assert.NoError(err)
			}))
			defer stubBackend.Close()

			sut := newTestServer(secret, stubBackend.Listener.Addr().String(), "")

			req := tc.buildRequest(t, require)
			req.Header.Set(constants.PrivatemodeContentLengthTokensHeader, "9999")

			resp := httptest.NewRecorder()
			sut.GetHandler().ServeHTTP(resp, req)
			assert.Equal(http.StatusOK, resp.Code)
		})
	}
}

func TestModelFromFormRequest(t *testing.T) {
	writeFile := func(fieldName string, size int) func(*multipart.Writer) error {
		return func(writer *multipart.Writer) error {
			part, err := writer.CreateFormFile(fieldName, "audio.mp3")
			if err != nil {
				return err
			}
			_, err = part.Write(make([]byte, size))
			return err
		}
	}
	writeField := func(name, value string) func(*multipart.Writer) error {
		return func(writer *multipart.Writer) error { return writer.WriteField(name, value) }
	}

	testCases := map[string]struct {
		parts     []func(*multipart.Writer) error
		mediaType string // replaces multipart/form-data in the Content-Type header if set
		truncate  int
		wantModel string
		wantErr   string
	}{
		"model after file": {
			parts:     []func(*multipart.Writer) error{writeFile("file", 1024*1024), writeField("model", "whisper")},
			wantModel: "whisper",
		},
		"first model wins": {
			parts:     []func(*multipart.Writer) error{writeField("model", "first"), writeField("model", "second")},
			wantModel: "first",
		},
		"file named model is ignored": {
			parts:     []func(*multipart.Writer) error{writeFile("model", 16), writeField("model", "whisper")},
			wantModel: "whisper",
		},
		"empty model": {
			parts:   []func(*multipart.Writer) error{writeField("model", "")},
			wantErr: "no model specified in request",
		},
		"missing model": {
			parts:   []func(*multipart.Writer) error{writeFile("file", 16)},
			wantErr: "no model specified in request",
		},
		"not multipart": {
			parts:     []func(*multipart.Writer) error{writeField("model", "whisper")},
			mediaType: "application/json",
			wantErr:   "parsing Content-Type header",
		},
		"multipart but not form-data": {
			parts:     []func(*multipart.Writer) error{writeField("model", "whisper")},
			mediaType: "multipart/mixed",
			wantErr:   "parsing Content-Type header",
		},
		"truncated file without model": {
			parts:    []func(*multipart.Writer) error{writeFile("file", 1024)},
			truncate: 100, // cuts off the closing boundary and the end of the file
			wantErr:  "parsing multipart form",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			req := prepareMultiPartRequest(t.Context(), require, constants.OpenAITranscriptionsEndpoint, func(writer *multipart.Writer) error {
				for _, writePart := range tc.parts {
					if err := writePart(writer); err != nil {
						return err
					}
				}
				return nil
			})
			body, err := io.ReadAll(req.Body)
			require.NoError(err)
			body = body[:len(body)-tc.truncate]
			if tc.mediaType != "" {
				contentType := req.Header.Get("Content-Type")
				req.Header.Set("Content-Type", strings.Replace(contentType, "multipart/form-data", tc.mediaType, 1))
			}
			req.Body = io.NopCloser(bytes.NewReader(body))

			gotModel, err := modelFromFormRequest(req)
			if tc.wantErr != "" {
				require.ErrorContains(err, tc.wantErr)
				assert.Equal(http.StatusBadRequest, forwarder.StatusFromError(err))
			} else {
				require.NoError(err)
				assert.Equal(tc.wantModel, gotModel)
			}

			// The body must remain readable for encryption and forwarding.
			bodyAfter, err := io.ReadAll(req.Body)
			require.NoError(err)
			assert.True(bytes.Equal(body, bodyAfter))
		})
	}
}

func TestAPIKeyFallback(t *testing.T) {
	for name, mode := range map[string]APIKeyFallback{
		"omitted": "",
		"always":  APIKeyFallbackAlways, "never": APIKeyFallbackNever, "if-placeholder": APIKeyFallbackIfPlaceholder,
	} {
		for _, header := range []string{
			"", "Bearer placeholder", "Bearer client-key", "Bearer Placeholder",
			"Bearer placeholder-suffix", "Bearer ", "Basic placeholder", "placeholder",
		} {
			t.Run(fmt.Sprintf("%s/%s", name, header), func(t *testing.T) {
				sut := New(http.DefaultClient, nil, Opts{APIKey: "configured-key", APIKeyFallback: mode}, slog.Default())
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
				if header != "" {
					req.Header.Set("Authorization", header)
				}
				sut.setStaticRequestHeaders(req)

				want := header
				switch name {
				case "always":
					want = "Bearer configured-key"
				case "if-placeholder":
					if header == "Bearer placeholder" {
						want = "Bearer configured-key"
					}
				}
				assert.Equal(t, want, req.Header.Get("Authorization"))
				if want == "" {
					assert.NotContains(t, req.Header, "Authorization")
				}
			})
		}
	}
}

func TestClientHeader(t *testing.T) {
	const clientID = "OpenRouter"
	sut := &Server{clientID: clientID}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test", http.NoBody)
	sut.setStaticRequestHeaders(req)

	assert.Equal(t, clientID, req.Header.Get(constants.PrivatemodeClientHeader))
}

func TestReadinessHandler(t *testing.T) {
	sut := &Server{log: slog.Default()}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/readyz", http.NoBody)
	resp := httptest.NewRecorder()
	sut.GetHandler().ServeHTTP(resp, req)

	assert.Equal(t, http.StatusNoContent, resp.Code)
}

// newTestServer returns a stub server for testing.
func newTestServer(secret secretmanager.Secret, backendAddr string, defaultCacheSalt string) *Server {
	return &Server{
		apiKey:                       testAPIKey,
		apiKeyFallback:               APIKeyFallbackNever,
		defaultCacheSalt:             defaultCacheSalt,
		sm:                           &stubSecretManager{secrets: []secretmanager.Secret{secret}},
		forwarder:                    forwarder.New(http.DefaultClient, backendAddr, forwarder.SchemeHTTP, forwarder.UpstreamAPI, slog.Default()),
		log:                          slog.Default(),
		nvidiaOCSPAllowUnknown:       true,
		nvidiaOCSPRevokedGracePeriod: time.Hour * 24,
	}
}

func fullEncryptionStubServer(secret secretmanager.Secret, handler func(r *http.Request) (map[string]string, error)) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log := slog.Default()

		se, err := encbody.InitializeServerExchange(secret.Data, r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, err = se.DecryptRequest(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		data, err := handler(r)
		if err != nil {
			log.ErrorContext(r.Context(), "handler error", "error", err)
			http.Error(w, fmt.Sprintf("handler error: %v", err), http.StatusBadRequest)
			return
		}

		responseJSON, err := json.Marshal(data)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		resp := &forwarder.UnaryResponse{Header: w.Header(), Body: responseJSON}
		resp.Header.Set("Content-Type", "application/json")
		if err := se.EncryptUnaryResponse(resp); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if _, err := w.Write(resp.Body); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}))
}

func prepareChatRequest(ctx context.Context, require *require.Assertions, content any, tools []any, cacheSalt string) *http.Request {
	req := prepareJSONRequest(ctx, require, constants.OpenAIChatCompletionsEndpoint, openai.ChatRequest{
		Model: "gpt-oss-120b",
		Messages: []openai.Message{
			{
				Role:    "user",
				Content: content,
			},
		},
		Tools:     tools,
		CacheSalt: cacheSalt,
	})
	req.Header.Set("Authorization", "Bearer "+testAPIKey)
	return req
}

type stubSecretManager struct {
	secrets    []secretmanager.Secret
	nextSecret int
}

func (s *stubSecretManager) LatestSecret(_ context.Context) (secretmanager.Secret, error) {
	if len(s.secrets) == 0 {
		return secretmanager.Secret{}, fmt.Errorf("no secrets available")
	}
	secret := s.secrets[s.nextSecret%len(s.secrets)]
	return secret, nil
}

func (s *stubSecretManager) ForceUpdate(_ context.Context) error {
	s.nextSecret = (s.nextSecret + 1) % len(s.secrets) // Reset to the next secret
	return nil
}

func makeErrorMsg(message string) string {
	msgBytes, err := json.Marshal(openai.APIErrorResponse{Error: openai.APIError{
		Message: message,
	}})
	if err != nil {
		panic(err)
	}
	return string(msgBytes)
}

func prepareJSONRequest(ctx context.Context, require *require.Assertions, path string, payload any) *http.Request {
	baseURL := "http://192.0.2.1:8080" // doesn't matter
	url := fmt.Sprintf("%s%s", baseURL, path)

	payloadBytes, err := json.Marshal(payload)
	require.NoError(err)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payloadBytes))
	require.NoError(err)

	req.Header.Set("Content-Type", "application/json")

	return req
}

func prepareMultiPartRequest(ctx context.Context, require *require.Assertions, path string, payloadFunc func(*multipart.Writer) error) *http.Request {
	baseURL := "http://192.0.2.1:8080" // doesn't matter
	url := fmt.Sprintf("%s%s", baseURL, path)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	require.NoError(payloadFunc(writer))
	require.NoError(writer.Close())

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, &body)
	require.NoError(err)

	req.Header.Set("Content-Type", writer.FormDataContentType())

	return req
}
