package api

import (
	"net/http/httptest"
	"testing"
)

func TestOpenModeGuard(t *testing.T) {
	s, _ := newTestServer(t)
	s.Hosts = []string{"manager"}
	get := func(host, origin, path string) int {
		r := httptest.NewRequest("GET", path, nil)
		r.Host = host
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		s.Router().ServeHTTP(w, r)
		return w.Code
	}
	const api = "/api/v1/agents"
	for _, c := range []struct {
		host, origin, path string
		want               int
	}{
		{"127.0.0.1:41234", "", api, 200},
		{"[::1]:8080", "", api, 200},
		{"localhost:8080", "http://localhost:5173", api, 200},
		{"manager:8080", "http://localhost:5173", api, 200}, // 콘솔 nginx 프록시
		{"evil.example:8080", "", api, 403},                 // DNS 리바인딩
		{"evil.example:8080", "http://evil.example:8080", api, 403},
		{"localhost.evil.example", "", api, 403},
		{"127.0.0.1:8080", "https://evil.example", api, 403}, // 교차 출처
		{"127.0.0.1:8080", "null", api, 403},
		{"evil.example", "", "/svc/gw/x", 403},
		{"evil.example", "", "/health", 200}, // 프로브
	} {
		if got := get(c.host, c.origin, c.path); got != c.want {
			t.Errorf("%s %s %s = %d want %d", c.host, c.origin, c.path, got, c.want)
		}
	}
	s.AuthMode = AuthOIDC // 토큰이 필요하므로 Host 로는 막지 않는다(401)
	if got := get("atlas.example", "", api); got != 401 {
		t.Errorf("oidc = %d want 401", got)
	}
}
