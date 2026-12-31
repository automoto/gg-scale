package controlpanel

import (
	"crypto/subtle"
	"net/http"

	"github.com/automoto/gg-scale/internal/webutil"
)

const csrfHeader = "X-CSRF-Token"

func (h *Handler) requireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !canWrite(r) {
			next.ServeHTTP(w, r)
			return
		}

		session, ok := sessionFromContext(r.Context())
		if !ok {
			http.Error(w, "missing session", http.StatusUnauthorized)
			return
		}
		token := r.Header.Get(csrfHeader)
		if token == "" {
			if !webutil.ParseForm(w, r) {
				return
			}
			token = r.Form.Get("_csrf")
		}
		// An empty token never matches, also when the computed one is empty.
		if session.CSRFToken == "" || subtle.ConstantTimeCompare([]byte(token), []byte(session.CSRFToken)) != 1 {
			http.Error(w, "invalid csrf token", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
