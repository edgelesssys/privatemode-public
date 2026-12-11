package httpapi_test

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edgelesssys/continuum/internal/oss/auth"
	"github.com/edgelesssys/continuum/internal/oss/httpapi"
	"github.com/stretchr/testify/require"
)

func TestDoResponseSize(t *testing.T) {
	const limit = 16 * 1024 * 1024
	for _, tc := range []struct {
		name    string
		size    int
		chunked bool
		gzip    bool
	}{
		{name: "below limit", size: limit - 1},
		{name: "at limit", size: limit},
		{name: "over limit", size: limit + 1},
		{name: "chunked at limit", size: limit, chunked: true},
		{name: "chunked over limit", size: limit + 1, chunked: true},
		{name: "decompressed over limit", size: limit + 1, gzip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.Repeat("x", tc.size)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.gzip {
					w.Header().Set("Content-Encoding", "gzip")
					writer := gzip.NewWriter(w)
					defer writer.Close()
					_, _ = io.WriteString(writer, body)
					return
				}
				if tc.chunked {
					_ = http.NewResponseController(w).Flush()
				} else {
					w.Header().Set("Content-Length", strconv.Itoa(tc.size))
				}
				_, _ = io.WriteString(w, body)
			}))
			defer server.Close()

			got, err := httpapi.Do(t.Context(), server.Client(), http.MethodGet, server.URL, nil, auth.APIKey("test"), nil)
			if tc.size > limit {
				require.ErrorContains(t, err, "response body exceeds")
				require.Nil(t, got)
			} else {
				require.NoError(t, err)
				require.Equal(t, body, string(got))
			}
		})
	}
}

func TestDoRejectsErrorWithoutReadingBody(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusBadGateway} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "sensitive response")
				_ = http.NewResponseController(w).Flush()
				<-r.Context().Done() // The body never finishes.
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			body, err := httpapi.Do(ctx, server.Client(), http.MethodGet, server.URL, nil, auth.APIKey("test"), nil)
			require.Nil(t, body)
			if status == http.StatusUnauthorized {
				require.ErrorIs(t, err, httpapi.ErrUnauthorized)
			} else {
				require.ErrorContains(t, err, "unexpected status code: 502")
			}
			require.NotContains(t, err.Error(), "sensitive response")
			require.NoError(t, ctx.Err())
		})
	}
}
