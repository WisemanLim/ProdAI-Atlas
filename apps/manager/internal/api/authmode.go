package api

import (
	"fmt"
	"net"
	"strings"
)

// ResolveAuthMode 는 ATLAS_AUTH_MODE 를 검증한다 (fail-closed): 미설정 = oidc, 모르는 값 = 기동 실패.
// off(모두 플랫폼 관리자)는 명시할 때만, 로컬 환경(APP_ENV=local·desktop)이고 접속 주소가 loopback 일 때만 허용한다.
// 컨테이너는 안에서 모든 인터페이스로 듣으므로, 호스트에 게시한 주소를 publish(ATLAS_PUBLISH_HOST)로 받아 대신 검사한다.
func ResolveAuthMode(mode, appEnv, listen, publish string) (string, error) {
	switch mode {
	case "", AuthOIDC:
		return AuthOIDC, nil
	case AuthOff:
	default:
		return "", fmt.Errorf("ATLAS_AUTH_MODE=%q 알 수 없는 값 — %s 또는 %s", mode, AuthOIDC, AuthOff)
	}
	if appEnv != "" && appEnv != "local" && appEnv != "desktop" {
		return "", fmt.Errorf("ATLAS_AUTH_MODE=off 는 APP_ENV=%s 에서 쓸 수 없음 — oidc 로 설정", appEnv)
	}
	host := publish
	if host == "" {
		var err error
		if host, _, err = net.SplitHostPort(listen); err != nil {
			return "", fmt.Errorf("ATLAS_LISTEN=%q: %w", listen, err)
		}
	}
	if !loopbackHost(host) {
		return "", fmt.Errorf("ATLAS_AUTH_MODE=off 는 loopback 에서만 허용 (현재 %q) — ATLAS_LISTEN=127.0.0.1:8080, 컨테이너는 BIND_HOST=127.0.0.1", host)
	}
	return AuthOff, nil
}

func loopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(h, "[]"))
	return ip != nil && ip.IsLoopback()
}
