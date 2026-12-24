package middleware

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"net/netip"
	"strings"
)

type contextKey string

const (
	ContextKeyClientIP contextKey = "clientIP"
	ContextKeyIPHash   contextKey = "ipHash"
)

// AdminAuth validates the backend API key for admin endpoints
func AdminAuth(apiKey string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			providedKey := r.Header.Get("X-Backend-Key")
			if providedKey == "" {
				providedKey = r.Header.Get("Authorization")
				providedKey = strings.TrimPrefix(providedKey, "Bearer ")
			}

			if subtle.ConstantTimeCompare([]byte(providedKey), []byte(apiKey)) != 1 {
				http.Error(w, `{"error": "unauthorized"}`, http.StatusUnauthorized)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// ClientIPMiddleware resolves the client IP, stores it with its hash in the context and
// sets RemoteAddr so the rate limiter uses it. Forwarding headers are only read when the
// direct peer is a private or loopback address, i.e. a local reverse proxy. header names
// an optional single-IP header that proxy is known to overwrite (e.g. CF-Connecting-IP).
func ClientIPMiddleware(header string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			clientIP := extractClientIP(r, header)
			r.RemoteAddr = clientIP

			ctx := context.WithValue(r.Context(), ContextKeyClientIP, clientIP)
			ctx = context.WithValue(ctx, ContextKeyIPHash, hashIP(clientIP))

			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// Shared address space, used by overlay networks such as Tailscale.
var sharedAddressSpace = netip.MustParsePrefix("100.64.0.0/10")

func isLocalProxy(ip netip.Addr) bool {
	return ip.IsLoopback() || ip.IsPrivate() || sharedAddressSpace.Contains(ip)
}

func extractClientIP(r *http.Request, header string) string {
	peerPort, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	client := peerPort.Addr().Unmap()
	if !isLocalProxy(client) {
		return client.String()
	}
	if header != "" {
		if ip, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get(header))); err == nil {
			return ip.Unmap().String()
		}
	}

	// Each proxy appends the peer it saw, so walk from the right and stop at the first
	// address that is not one of our proxies; anything further left is client-supplied.
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		ip, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		ip = ip.Unmap()
		if i == len(hops)-1 || !isLocalProxy(ip) {
			client = ip
		}
		if !isLocalProxy(ip) {
			break
		}
	}
	return client.String()
}

func hashIP(ip string) string {
	hash := sha256.Sum256([]byte(ip))
	return hex.EncodeToString(hash[:8]) // First 8 bytes for privacy
}

func GetClientIP(ctx context.Context) string {
	if ip, ok := ctx.Value(ContextKeyClientIP).(string); ok {
		return ip
	}
	return ""
}

func GetIPHash(ctx context.Context) string {
	if hash, ok := ctx.Value(ContextKeyIPHash).(string); ok {
		return hash
	}
	return ""
}
