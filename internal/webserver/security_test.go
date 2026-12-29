package webserver

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidateListenSecurity(t *testing.T) {
	tests := []struct {
		name, host, user, password string
		wantErr                    bool
	}{
		{name: "loopback ipv4 without auth", host: "127.0.0.1"},
		{name: "localhost without auth", host: "localhost"},
		{name: "loopback ipv6 without auth", host: "::1"},
		{name: "remote with auth", host: "0.0.0.0", user: "admin", password: "secret"},
		{name: "remote without auth", host: "0.0.0.0", wantErr: true},
		{name: "remote with missing password", host: "0.0.0.0", user: "admin", wantErr: true},
		{name: "loopback with partial credentials", host: "127.0.0.1", user: "admin", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateListenSecurity(tt.host, tt.user, tt.password)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validateListenSecurity() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestBasicAuthMiddleware(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	handler := (&Server{}).withSecurityHeaders(next, "admin", "secret")

	tests := []struct {
		name           string
		user, password string
		wantStatus     int
	}{
		{name: "missing credentials", wantStatus: http.StatusUnauthorized},
		{name: "wrong password", user: "admin", password: "wrong", wantStatus: http.StatusUnauthorized},
		{name: "valid credentials", user: "admin", password: "secret", wantStatus: http.StatusNoContent},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
			if tt.user != "" {
				req.SetBasicAuth(tt.user, tt.password)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatal("security response headers were not applied")
			}
			if tt.wantStatus == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") == "" {
				t.Fatal("missing WWW-Authenticate challenge")
			}
		})
	}
}

func TestLoopbackHostDetection(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "::1", "localhost"} {
		if !isLoopbackHost(host) {
			t.Errorf("%q should be recognized as loopback", host)
		}
	}
	for _, host := range []string{"0.0.0.0", "::", "192.0.2.10", "example.com"} {
		if isLoopbackHost(host) {
			t.Errorf("%q must not be recognized as loopback", host)
		}
	}
}
