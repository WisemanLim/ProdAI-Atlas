package api

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/gin-gonic/gin"
)

// hostName 은 Host 헤더에서 포트·대괄호·끝점을 뗀 소문자 이름이다.
func hostName(hostport string) string {
	h := hostport
	if u, err := url.Parse("//" + hostport); err == nil {
		h = u.Hostname()
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

// AllowedHosts 는 ATLAS_ALLOWED_HOSTS(쉼표)를 읽는다 — 컨테이너 안 서비스 이름처럼 loopback 이 아닌 Host.
func AllowedHosts() []string {
	var out []string
	for h := range strings.SplitSeq(os.Getenv("ATLAS_ALLOWED_HOSTS"), ",") {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, hostName(h))
		}
	}
	return out
}

func (s *Server) hostListed(host string) bool {
	if loopbackHost(host) {
		return true
	}
	for _, h := range s.Hosts {
		if h == host {
			return true
		}
	}
	return false
}

// openModeGuard 는 인증 없는(off) 모드를 브라우저의 다른 사이트로부터 지킨다: DNS 리바인딩은 Host 가 외부 이름이고,
// 교차 출처 요청은 Origin 이 다르다. IP 리터럴 Host 는 리바인딩으로 만들 수 없어 통과. oidc 모드는 토큰이 막으므로 검사하지 않는다.
func (s *Server) openModeGuard(c *gin.Context) {
	if s.authOn() || c.Request.URL.Path == "/health" {
		return
	}
	host := hostName(c.Request.Host)
	if !s.hostListed(host) && net.ParseIP(host) == nil {
		fail(c, http.StatusForbidden, "host_not_allowed", "허용하지 않은 Host "+host+" — ATLAS_ALLOWED_HOSTS 에 추가", nil)
		return
	}
	if o := c.GetHeader("Origin"); o != "" {
		if u, err := url.Parse(o); err != nil || u.Host == "" || (u.Host != c.Request.Host && !s.hostListed(hostName(u.Host))) {
			fail(c, http.StatusForbidden, "origin_not_allowed", "허용하지 않은 Origin", nil)
		}
	}
}
