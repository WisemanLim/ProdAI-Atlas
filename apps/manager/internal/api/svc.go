package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"atlas-manager/internal/iam"
)

// ParseServices 는 ATLAS_SVC_URLS="gw=http://gateway:8080,ob=http://agent-ob:8000" 형식을 읽는다.
func ParseServices(spec string) map[string]*url.URL {
	out := map[string]*url.URL{}
	for _, kv := range strings.Split(spec, ",") {
		name, raw, ok := strings.Cut(strings.TrimSpace(kv), "=")
		if !ok || name == "" {
			continue
		}
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			out[name] = u
		}
	}
	return out
}

// tenantInPath 는 테넌트가 경로에 있는 서비스 API 다 — 조직 문맥과 같아야 한다.
var tenantInPath = map[string]*regexp.Regexp{
	"gr":     regexp.MustCompile(`^/+v1/+guard/+policies/+([^/]+)`),
	"mcpreg": regexp.MustCompile(`^/+v0\.1/+tenants/+([^/]+)`),
	"mcpgw":  regexp.MustCompile(`^/+(?:t|v1/+virtual-servers)/+([^/]+)`),
	"rpt":    regexp.MustCompile(`^/+v1/+plans/+([^/]+)`),
}

const maxSvcBody = 8 << 20

// proxyService 는 콘솔이 같은 출처로 플랫폼 서비스(게이트웨이·관측·평가·가드·레지스트리·루프)를 부르게 하는 역방향 프록시다.
// 허용 목록에 있는 서비스만 중계한다. 인증 모드에서는 조회 = 조직 viewer, 변경 = 프로젝트 operator, /admin 경로 = 플랫폼 관리자,
// tenant 는 조직 문맥으로 강제하고 사용자 토큰은 하위 서비스로 넘기지 않는다(토큰 패스스루 금지).
// 검증한 신원·조직·권한은 Manager 가 서명한 X-Atlas-Identity 로 전달한다 — 하위 서비스는 본문의 자기 신고 대신 이 값만 믿는다.
func (s *Server) proxyService(c *gin.Context) {
	name := c.Param("name")
	target, ok := s.Services[name]
	if !ok {
		fail(c, http.StatusNotFound, "unknown_service", "프록시 대상 서비스 없음", gin.H{"name": name})
		return
	}
	org := orgOf(c)
	if s.authOn() {
		switch {
		case strings.Contains(c.Param("path"), "/admin"):
			if !principal(c).PlatformAdmin {
				fail(c, http.StatusForbidden, "forbidden", "서비스 관리 API 는 플랫폼 관리자만", nil)
				return
			}
		case c.Request.Method == http.MethodGet:
			if !s.require(c, "viewer", orgObj(org)) {
				return
			}
		default:
			if !s.require(c, "operator", projObj(org, firstNonEmpty(c.GetHeader("X-Atlas-Project"), "default"))) {
				return
			}
		}
		if _, ok := s.orgGuard(c, org); !ok || !s.forceTenant(c, name, org) {
			return
		}
	}
	identity, err := s.svcIdentity(c, name, org)
	if err != nil {
		fail(c, http.StatusInternalServerError, "internal", err.Error(), nil)
		return
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.FlushInterval = -1 // SSE(런 이벤트) 즉시 전달
	rp.Director = func(r *http.Request) {
		r.URL.Scheme, r.URL.Host, r.Host = target.Scheme, target.Host, target.Host
		r.URL.Path = singleJoin(target.Path, c.Param("path"))
		r.Header.Del("Cookie")
		r.Header.Del(identityHeader)
		if identity != "" {
			r.Header.Set(identityHeader, identity)
		}
		if s.authOn() {
			r.Header.Del("Authorization")
			r.Header.Set("X-Atlas-Org", org)
			r.Header.Set("Baggage", mergeBaggage(strings.Join(r.Header.Values("Baggage"), ","), "atlas.tenant="+org))
		}
	}
	rp.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, err error) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":"service_unreachable","message":"` + strings.ReplaceAll(err.Error(), `"`, `'`) + `"}`))
	}
	rp.ServeHTTP(c.Writer, c.Request)
}

const identityHeader = "X-Atlas-Identity"

// svcIdentity 는 하위 서비스가 검증할 단기 신원 토큰이다 (aud=svc:{name}). 권한은 여기서 확인한 것만 scope 로 싣는다.
func (s *Server) svcIdentity(c *gin.Context, name, org string) (string, error) {
	if s.Signer == nil {
		return "", nil
	}
	p := principal(c)
	var scopes []string
	if !s.authOn() || p.PlatformAdmin {
		scopes = append(scopes, "platform:admin")
	}
	if s.can(c, "admin", orgObj(org)) {
		scopes = append(scopes, "pii:reveal")
	}
	return s.Signer.MintClaims(iam.TenantClaims{Org: org, Scope: strings.Join(scopes, " "),
		RegisteredClaims: jwt.RegisteredClaims{Subject: firstNonEmpty(p.Sub, "anonymous"), Audience: jwt.ClaimStrings{"svc:" + name}}}, 5*time.Minute)
}

// forceTenant 는 요청의 모든 tenant·org 표기(경로·반복된 query·본문)를 조직 문맥과 대조하고, 하위 서비스에는 조직 값 하나만 남긴다.
// 거짓이면 응답을 이미 썼다.
func (s *Server) forceTenant(c *gin.Context, name, org string) bool {
	same := func(v any) bool {
		if v == nil || v == "" || v == org {
			return true
		}
		s.audit(c, org, "security.tenant_mismatch", "svc:"+name, "denied", nil, nil, map[string]any{"requested": v})
		fail(c, http.StatusForbidden, "tenant_mismatch", "요청 tenant 가 조직 문맥과 다름", nil)
		return false
	}
	if re := tenantInPath[name]; re != nil {
		if m := re.FindStringSubmatch(c.Param("path")); m != nil && !same(m[1]) {
			return false
		}
	}
	q, err := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil {
		fail(c, http.StatusBadRequest, "bad_request", "query 형식 오류", nil)
		return false
	}
	for _, k := range []string{"tenant", "org"} {
		for _, v := range q[k] {
			if !same(v) {
				return false
			}
		}
		q.Set(k, org)
	}
	c.Request.URL.RawQuery = q.Encode()

	if c.Request.Body == nil {
		return true
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, maxSvcBody+1))
	if err != nil {
		fail(c, http.StatusBadRequest, "bad_request", err.Error(), nil)
		return false
	}
	if len(raw) > maxSvcBody {
		fail(c, http.StatusRequestEntityTooLarge, "body_too_large", "본문 8MiB 이하", nil)
		return false
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		body, err := decodeJSON(raw)
		if err != nil && (c.ContentType() == "" || strings.Contains(c.ContentType(), "json")) {
			fail(c, http.StatusBadRequest, "bad_request", "JSON 본문 형식 오류", nil)
			return false
		}
		if m, ok := body.(map[string]any); ok { // Content-Type 과 무관하게 본다 — 하위 서비스는 타입을 보지 않고 읽기도 한다
			objs := []map[string]any{m}
			if evs, ok := m["events"].([]any); ok { // 묶음 수집: 항목마다 tenant 를 가진다
				for _, e := range evs {
					if em, ok := e.(map[string]any); ok {
						objs = append(objs, em)
					}
				}
			}
			for _, o := range objs {
				if !same(o["tenant"]) || !same(o["org"]) {
					return false
				}
				o["tenant"] = org
			}
			if _, ok := m["org"]; ok {
				m["org"] = org
			}
			raw, _ = json.Marshal(m)
		}
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(raw))
	c.Request.ContentLength = int64(len(raw))
	c.Request.TransferEncoding = nil
	return true
}

// decodeJSON 은 숫자 정밀도를 지키고 뒤에 붙은 데이터를 거부한다.
func decodeJSON(raw []byte) (any, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("trailing data")
	}
	return v, nil
}

func singleJoin(a, b string) string {
	return strings.TrimRight(a, "/") + "/" + strings.TrimLeft(b, "/")
}
