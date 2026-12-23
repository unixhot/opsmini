package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestRateLimiterIgnoresSpoofedForwardedHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	if err := r.SetTrustedProxies(nil); err != nil {
		t.Fatalf("SetTrustedProxies(nil): %v", err)
	}
	limiter := NewRateLimiter(2, time.Minute)
	r.POST("/api/v1/auth/login", limiter.Limit(), func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	do := func(xff, xri string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", nil)
		req.RemoteAddr = "192.0.2.10:12345"
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		if xri != "" {
			req.Header.Set("X-Real-IP", xri)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}

	if code := do("", ""); code != http.StatusOK {
		t.Fatalf("request 1 = %d, want 200", code)
	}
	if code := do("", ""); code != http.StatusOK {
		t.Fatalf("request 2 = %d, want 200", code)
	}
	// 伪造不同 X-Forwarded-For / X-Real-IP 不得绕过基于真实来源 IP 的限流
	if code := do("198.51.100.1", ""); code != http.StatusTooManyRequests {
		t.Fatalf("spoofed X-Forwarded-For request = %d, want 429", code)
	}
	if code := do("", "198.51.100.2"); code != http.StatusTooManyRequests {
		t.Fatalf("spoofed X-Real-IP request = %d, want 429", code)
	}
}
