package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestResolveAuthModeFailsClosed(t *testing.T) {
	for _, c := range []struct{ mode, env, listen, publish, want string }{
		{"", "local", "127.0.0.1:8080", "", AuthOIDC},
		{"oidc", "prod", ":8080", "0.0.0.0", AuthOIDC},
		{"off", "local", "127.0.0.1:8080", "", AuthOff},
		{"off", "desktop", "127.0.0.1:41234", "", AuthOff},
		{"off", "", "localhost:8080", "", AuthOff},
		{"off", "local", "[::1]:8080", "", AuthOff},
		{"off", "local", ":8080", "127.0.0.1", AuthOff}, // compose: 호스트 게시 주소가 loopback
		{"off", "local", ":8080", "", ""},
		{"off", "local", "0.0.0.0:8080", "", ""},
		{"off", "local", ":8080", "0.0.0.0", ""},
		{"off", "prod", "127.0.0.1:8080", "", ""},
		{"OIDC", "local", "127.0.0.1:8080", "", ""},
		{"on", "local", "127.0.0.1:8080", "", ""},
		{"OFF", "local", "127.0.0.1:8080", "", ""},
	} {
		got, err := ResolveAuthMode(c.mode, c.env, c.listen, c.publish)
		if got != c.want || (err != nil) != (c.want == "") {
			t.Errorf("%+v → %q %v", c, got, err)
		}
	}
}

// 모드가 정확히 off 가 아니면(미설정·오타) 익명 요청은 관리자가 되지 않는다.
func TestUnknownAuthModeIsNotAnonymousAdmin(t *testing.T) {
	for _, mode := range []string{"", "OIDC", "on"} {
		s, _ := newTestServer(t)
		s.AuthMode = mode
		w := httptest.NewRecorder()
		s.Router().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/agents", nil))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("mode %q → %d", mode, w.Code)
		}
	}
}
