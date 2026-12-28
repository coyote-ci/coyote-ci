package http

import "net/http"

func GateInstallationAccess(next http.Handler, confirmed func() bool, probes ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.RawPath == "" && (req.Method == http.MethodGet || req.Method == http.MethodHead) {
			for _, probe := range probes {
				if req.URL.Path == probe {
					next.ServeHTTP(w, req)
					return
				}
			}
		}
		if confirmed != nil && confirmed() {
			next.ServeHTTP(w, req)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "installation unavailable", http.StatusServiceUnavailable)
	})
}
