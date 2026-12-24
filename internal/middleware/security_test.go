package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/httprate"
)

func TestExtractClientIP(t *testing.T) {
	for _, tc := range []struct {
		name, peer, header string
		set                map[string]string
		want               string
	}{
		{"direct client cannot spoof", "203.0.113.9:1", "CF-Connecting-IP", map[string]string{"X-Forwarded-For": "1.1.1.1", "CF-Connecting-IP": "1.1.1.1"}, "203.0.113.9"},
		{"unconfigured headers ignored", "10.0.0.2:1", "", map[string]string{"True-Client-IP": "1.1.1.1", "X-Real-IP": "1.1.1.1", "CF-Connecting-IP": "1.1.1.1"}, "10.0.0.2"},
		{"configured header", "10.0.0.2:1", "CF-Connecting-IP", map[string]string{"CF-Connecting-IP": "203.0.113.9", "X-Forwarded-For": "10.0.0.3"}, "203.0.113.9"},
		{"rightmost public hop", "10.0.0.2:1", "", map[string]string{"X-Forwarded-For": "1.1.1.1, 203.0.113.9, 10.0.0.3"}, "203.0.113.9"},
		{"LAN client", "10.0.0.2:1", "", map[string]string{"X-Forwarded-For": "10.9.9.9, 192.168.0.5"}, "192.168.0.5"},
		{"garbage", "10.0.0.2:1", "CF-Connecting-IP", map[string]string{"CF-Connecting-IP": "x", "X-Forwarded-For": "x"}, "10.0.0.2"},
		{"IPv6", "[2001:db8::1]:1", "", nil, "2001:db8::1"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.peer
		for k, v := range tc.set {
			r.Header.Set(k, v)
		}
		if got := extractClientIP(r, tc.header); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestRateLimitCannotBeSpoofed(t *testing.T) {
	h := ClientIPMiddleware("")(httprate.LimitByIP(2, time.Hour)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
	blocked := 0
	for i := byte('0'); i < '9'; i++ {
		r := httptest.NewRequest("POST", "/", nil)
		r.RemoteAddr = "10.0.0.2:1"
		r.Header.Set("True-Client-IP", "1.2.3."+string(i))
		r.Header.Set("X-Forwarded-For", "1.2.3."+string(i)+", 203.0.113.9")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code == http.StatusTooManyRequests {
			blocked++
		}
	}
	if blocked != 7 {
		t.Errorf("blocked %d of 9 requests, want 7", blocked)
	}
}

func TestShareCookieBoundToPassword(t *testing.T) {
	m := NewShareSessionManager("key")
	token := m.CreateSessionToken("share", "hash1")
	if got, ok := m.ValidateSessionToken(token, "hash1"); !ok || got != "share" {
		t.Error("valid cookie rejected")
	}
	if _, ok := m.ValidateSessionToken(token, "hash2"); ok {
		t.Error("cookie survived a password change")
	}
}
