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
	"github.com/edgelesssys/continuum/inference-proxy/internal/adapter/unstructured"
	"github.com/edgelesssys/continuum/inference-proxy/internal/encforward"
	"github.com/edgelesssys/continuum/internal/oss/constants"
	"github.com/edgelesssys/continuum/internal/oss/encbody"
	"github.com/edgelesssys/continuum/internal/oss/forwarder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serve sends body to endpoint through the OpenAI, Anthropic and unstructured adapters, encrypted
// like a client does. prepare, if set, edits the request before encryption. It returns the
// response, the client to decrypt it and the bodies that reached the workload.
func serve(t *testing.T, endpoint, body string, prepare func(*http.Request)) (*httptest.ResponseRecorder, *encbody.ClientExchange, chan string) {
	t.Helper()
	ocspFile := filepath.Join(t.TempDir(), "ocsp.json")
	require.NoError(t, os.WriteFile(ocspFile, []byte("[]"), 0o600))
	upstreamBodies := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		upstreamBodies <- string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(upstream.Close)
	log := slog.New(slog.DiscardHandler)
	plain := forwarder.New(upstream.Client(), strings.TrimPrefix(upstream.URL, "http://"), "http", forwarder.UpstreamModel, log)
	secret := bytes.Repeat([]byte{1}, 32)
	secrets := &adaptertest.Secrets{SecretMap: map[string][]byte{"some-id": secret}}
	f := encforward.New(plain, secrets)
	tasks := []string{constants.WorkloadTaskGenerate}
	openaiAdapter, err := openai.New(tasks, secrets, ocspFile, f, nil, log)
	require.NoError(t, err)
	anthropicAdapter, err := anthropic.New(tasks, secrets, ocspFile, f, nil, log)
	require.NoError(t, err)
	unstructuredAdapter, err := unstructured.New(f, log)
	require.NoError(t, err)
	mux := http.NewServeMux()
	for _, a := range []adapter.InferenceAdapter{openaiAdapter, anthropicAdapter, unstructuredAdapter} {
		a.RegisterRoutes(mux)
	}

	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(constants.PrivatemodeSecretIDHeader, "some-id")
	if prepare != nil {
		prepare(r)
	}
	client, err := encbody.InitializeClientExchange(secret)
	require.NoError(t, err)
	require.NoError(t, client.EncryptRequest(r, nil))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w, client, upstreamBodies
}
