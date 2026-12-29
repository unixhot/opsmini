package middleware

import (
	"crypto/subtle"
	"encoding/base64"
	"net"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// MetricsAuth validates optional Basic authentication for the /metrics endpoint.
// credsProvider returns (username, password) on each request; an empty username
// disables authentication (allow all) — the panel keeps supporting a standalone
// Prometheus scraping it without auth.
//
// Authentication scheme: Authorization: Basic base64(user:pass). This is the only
// scheme node_exporter targets support natively, via Prometheus `basic_auth`.
// The optional cidrProvider narrows access to a comma-separated CIDR allowlist;
// an empty list means no restriction.
func MetricsAuth(credsProvider func() (string, string), cidrProvider ...func() string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if len(cidrProvider) > 0 && cidrProvider[0] != nil {
			if !cidrAllowed(c.Request.RemoteAddr, cidrProvider[0]()) {
				c.AbortWithStatus(http.StatusForbidden)
				return
			}
		}
		user, pass := credsProvider()
		if user == "" {
			c.Next()
			return
		}
		auth := c.GetHeader("Authorization")
		if !strings.HasPrefix(auth, "Basic ") {
			c.Header("WWW-Authenticate", `Basic realm="metrics"`)
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		got := strings.TrimPrefix(auth, "Basic ")
		decoded, err := base64.StdEncoding.DecodeString(got)
		if err != nil {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		parts := strings.SplitN(string(decoded), ":", 2)
		if len(parts) != 2 {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		userOK := subtle.ConstantTimeCompare([]byte(parts[0]), []byte(user)) == 1
		passOK := subtle.ConstantTimeCompare([]byte(parts[1]), []byte(pass)) == 1
		if !userOK || !passOK {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		c.Next()
	}
}

func cidrAllowed(remoteAddr, list string) bool {
	list = strings.TrimSpace(list)
	if list == "" {
		return true
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, entry := range strings.Split(list, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		_, network, err := net.ParseCIDR(entry)
		if err != nil {
			continue
		}
		if network.Contains(ip) {
			return true
		}
	}
	return false
}
