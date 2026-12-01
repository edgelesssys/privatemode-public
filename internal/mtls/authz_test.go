package mtls

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRequireClientDNSSAN(t *testing.T) {
	const expected = "inference-proxy"

	testCases := map[string]struct {
		tlsState   *tls.ConnectionState
		wantStatus int
		wantInner  bool
	}{
		"matching SAN passes": {
			tlsState: &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{DNSNames: []string{
				"inference-proxy",
				"inference-proxy-gptoss-0.continuum-6a4149.svc.cluster.local",
			}}}},
			wantStatus: http.StatusOK,
			wantInner:  true,
		},
		"wrong SAN is forbidden": {
			tlsState:   &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{DNSNames: []string{"apigateway"}}}},
			wantStatus: http.StatusForbidden,
			wantInner:  false,
		},
		"no peer cert is unauthorized": {
			tlsState:   &tls.ConnectionState{},
			wantStatus: http.StatusUnauthorized,
			wantInner:  false,
		},
		"no TLS at all is unauthorized": {
			tlsState:   nil,
			wantStatus: http.StatusUnauthorized,
			wantInner:  false,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			innerCalled := false
			inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				innerCalled = true
				w.WriteHeader(http.StatusOK)
			})
			mw := RequireClientDNSSAN(expected, inner)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/SubmitUsageReport", http.NoBody)
			req.TLS = tc.tlsState
			rec := httptest.NewRecorder()

			mw.ServeHTTP(rec, req)

			assert.Equal(t, tc.wantStatus, rec.Code)
			assert.Equal(t, tc.wantInner, innerCalled)
		})
	}
}
