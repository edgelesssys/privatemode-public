package mtls

import "net/http"

// RequireClientDNSSAN is a middleware rejecting requests whose verified client certificate does not
// carry expectedSAN as a DNS SAN.
func RequireClientDNSSAN(expectedSAN string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "client certificate required", http.StatusUnauthorized)
			return
		}
		if err := r.TLS.PeerCertificates[0].VerifyHostname(expectedSAN); err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
