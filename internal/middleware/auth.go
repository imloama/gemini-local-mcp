package middleware

import (
	"crypto/subtle"
	"net/http"
	"strings"
)

// APIKeyAuth 校验请求头中的 API Key（支持 Authorization: Bearer 和 X-API-Key）
func APIKeyAuth(expectedKey string) func(http.Handler) http.Handler {
	expected := []byte(expectedKey)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := extractToken(r)
			if len(token) == 0 || subtle.ConstantTimeCompare([]byte(token), expected) != 1 {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func extractToken(r *http.Request) string {
	if auth := r.Header.Get("Authorization"); auth != "" {
		if strings.HasPrefix(auth, "Bearer ") {
			return strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
	}
	return strings.TrimSpace(r.Header.Get("X-API-Key"))
}
