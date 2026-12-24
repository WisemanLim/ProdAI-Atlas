package api

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"

	"atlas-manager/internal/iam"
	"atlas-manager/internal/manifest"
	"atlas-manager/internal/secrets"
	"atlas-manager/internal/store"
)

// 비밀 중개 (FR-PLT-SEC-01·03·08): 조직 관리자는 쓰기·회전·삭제만(값 조회 불가 — write-only),
// 값은 매니페스트 spec.secrets[] 에 선언한 에이전트만 자기 단기 토큰으로 읽는다. 모든 접근은 감사 로그(IAM-08)에 남긴다.

var secretNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

const agentAudience = "atlas-manager"

// SharedAgentScope 는 여러 조직의 런을 처리하는 플랫폼 공용 에이전트 표시다. 부트스트랩 서비스 키만 가진다(KnownScopes 에 없어 API 로 발급 불가).
const SharedAgentScope = "agents:shared"

// GatewayAudience 는 MCP 게이트웨이 전용 토큰 대상이다 (FR-MCP-HOST-07) — Manager API 에는 쓸 수 없고, 게이트웨이는 이 aud 만 받는다.
const GatewayAudience = "atlas-mcp-gateway"

func secretPath(org, name string) string { return "orgs/" + org + "/" + name }

func (s *Server) secretsReady(c *gin.Context) bool {
	if s.Secrets == nil {
		fail(c, http.StatusServiceUnavailable, "secrets_disabled", "비밀 저장소 미설정 (ATLAS_SECRET_STORE)", nil)
		return false
	}
	return true
}

func (s *Server) listSecrets(c *gin.Context) {
	org := c.Param("org")
	if !s.secretsReady(c) || !s.require(c, "admin", orgObj(org)) {
		return
	}
	ms, err := s.Secrets.List(c, "orgs/"+org)
	if err != nil {
		fail(c, http.StatusBadGateway, "secret_backend", err.Error(), nil)
		return
	}
	items := make([]gin.H, 0, len(ms))
	for _, m := range ms {
		items = append(items, gin.H{"name": strings.TrimPrefix(m.Path, "orgs/"+org+"/"), "version": m.Version, "updatedAt": m.UpdatedAt})
	}
	c.JSON(http.StatusOK, gin.H{"items": items, "backend": s.Secrets.Kind()})
}

func (s *Server) writeSecret(c *gin.Context, rotate bool) {
	org, name := c.Param("org"), c.Param("name")
	if !s.secretsReady(c) {
		return
	}
	if _, ok := s.orgGuard(c, org); !ok {
		return
	}
	// 서비스 키(secrets:write)는 자기 조직의 svc- 접두 비밀만 만든다 (X-MKT 설치 파라미터) — 플랫폼 비밀 덮어쓰기·회전 불가
	if p := principal(c); !(p.Kind == "apikey" && p.Org == org && p.HasScope("secrets:write") && strings.HasPrefix(name, "svc-") && !rotate) &&
		!s.require(c, "admin", orgObj(org)) {
		return
	}
	var r struct {
		Value string `json:"value"`
	}
	if err := c.ShouldBindJSON(&r); err != nil || r.Value == "" || len(r.Value) > 64<<10 || !secretNameRe.MatchString(name) {
		fail(c, http.StatusBadRequest, "bad_request", "name: 소문자·숫자·._- 1~63자, value: 1B~64KiB", nil)
		return
	}
	var prev, cur secrets.Meta
	var err error
	action := "secret.write"
	if rotate {
		action = "secret.rotate"
		prev, cur, err = s.Secrets.Rotate(c, secretPath(org, name), r.Value)
	} else {
		cur, err = s.Secrets.Put(c, secretPath(org, name), r.Value)
	}
	if err != nil {
		fail(c, http.StatusBadGateway, "secret_backend", err.Error(), nil)
		return
	}
	s.audit(c, org, action, "secret:"+name, "success", gin.H{"version": prev.Version}, gin.H{"version": cur.Version}, map[string]any{"backend": s.Secrets.Kind()})
	s.emit(c, "plt.secret."+map[bool]string{true: "rotated", false: "written"}[rotate], gin.H{"org": org, "name": name, "version": cur.Version})
	out := gin.H{"name": name, "version": cur.Version, "updatedAt": cur.UpdatedAt}
	if rotate {
		out["previousVersion"] = prev.Version
	}
	c.JSON(http.StatusOK, out)
}

func (s *Server) putSecret(c *gin.Context)    { s.writeSecret(c, false) }
func (s *Server) rotateSecret(c *gin.Context) { s.writeSecret(c, true) }

func (s *Server) deleteSecret(c *gin.Context) {
	org, name := c.Param("org"), c.Param("name")
	if !s.secretsReady(c) || !s.require(c, "admin", orgObj(org)) {
		return
	}
	if err := s.Secrets.Delete(c, secretPath(org, name)); errors.Is(err, secrets.ErrNotFound) {
		fail(c, http.StatusNotFound, "not_found", "비밀 없음", nil)
		return
	} else if err != nil {
		fail(c, http.StatusBadGateway, "secret_backend", err.Error(), nil)
		return
	}
	s.audit(c, org, "secret.delete", "secret:"+name, "success", nil, nil, nil)
	c.Status(http.StatusNoContent)
}

// agentToken 은 에이전트 단기 토큰(ES256, 15분, aud=atlas-manager, sub=agent:{id})을 발급한다.
// 호출자: 같은 조직의 agents:write 범위 API 키(자가 등록 서비스 키) 또는 플랫폼 관리자.
func (s *Server) agentToken(c *gin.Context) {
	if s.Signer == nil {
		fail(c, http.StatusServiceUnavailable, "signer_disabled", "서명 키 없음", nil)
		return
	}
	a, ok := s.findAgent(c, "developer")
	if !ok {
		return
	}
	aud := c.DefaultQuery("audience", agentAudience)
	if !s.peerAudience(c, a.OrgID, aud) { // 워크로드 신원 (FR-PLT-IAM-07): aud = 상대(peer) 별로 좁힌다
		fail(c, http.StatusBadRequest, "bad_audience", "audience = "+agentAudience+" | "+GatewayAudience+" | agent:{id}(같은 조직) | mcp:{name}", nil)
		return
	}
	env := c.DefaultQuery("env", "dev")
	spiffe := iam.SpiffeID(a.OrgID, a.Project, env, a.Name)
	scope := ""
	if p := principal(c); p.Kind == "apikey" && aud == agentAudience && sliceHas(p.Scopes, SharedAgentScope) {
		scope = SharedAgentScope
	}
	tok, err := s.Signer.MintClaims(iam.TenantClaims{Org: a.OrgID, Proj: a.Project, Env: env, SpiffeID: spiffe, Scope: scope,
		RegisteredClaims: jwt.RegisteredClaims{Subject: "agent:" + a.ID, Audience: jwt.ClaimStrings{aud}}}, 15*time.Minute)
	if err != nil {
		fail(c, http.StatusInternalServerError, "internal", err.Error(), nil)
		return
	}
	c.JSON(http.StatusOK, gin.H{"token": tok, "expiresIn": 900, "agentId": a.ID, "audience": aud, "spiffeId": spiffe})
}

// readSecret 은 에이전트 전용 값 조회다: 토큰의 에이전트 → 현재 리비전 매니페스트 spec.secrets[] 에 선언된 이름만.
func (s *Server) readSecret(c *gin.Context) {
	p := principal(c)
	name := c.Param("name")
	if p.Kind != "agent" {
		fail(c, http.StatusForbidden, "agent_only", "비밀 값은 선언한 에이전트만 자기 토큰으로 읽을 수 있음 (관리자는 쓰기·회전만)", nil)
		return
	}
	if !s.secretsReady(c) {
		return
	}
	agentID := strings.TrimPrefix(p.Sub, "agent:")
	var a store.Agent
	var rev store.Revision
	if err := s.DB.WithContext(c).First(&a, "id = ? AND org_id = ?", agentID, p.Org).Error; err != nil {
		fail(c, http.StatusForbidden, "unknown_agent", "에이전트 없음", nil)
		return
	}
	if err := s.DB.WithContext(c).First(&rev, "agent_id = ? AND rev = ?", a.ID, a.CurrentRev).Error; err != nil {
		fail(c, http.StatusInternalServerError, "internal", err.Error(), nil)
		return
	}
	m, _ := manifest.Parse([]byte(rev.Manifest))
	if m == nil || !m.SecretNames()[name] {
		s.audit(c, p.Org, "secret.read", "secret:"+name, "denied", nil, nil, map[string]any{"agent": a.Name, "reason": "not declared in spec.secrets"})
		fail(c, http.StatusForbidden, "secret_not_declared", "매니페스트 spec.secrets 에 선언하지 않은 비밀", gin.H{"agent": a.Name, "secret": name})
		return
	}
	sec, err := s.Secrets.Get(c, secretPath(p.Org, name))
	if errors.Is(err, secrets.ErrNotFound) {
		s.audit(c, p.Org, "secret.read", "secret:"+name, "not_found", nil, nil, map[string]any{"agent": a.Name})
		fail(c, http.StatusNotFound, "not_found", "비밀 없음", nil)
		return
	}
	if err != nil {
		fail(c, http.StatusBadGateway, "secret_backend", err.Error(), nil)
		return
	}
	s.audit(c, p.Org, "secret.read", "secret:"+name, "success", nil, gin.H{"version": sec.Version}, map[string]any{"agent": a.Name, "unit": a.UnitID})
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"name": name, "version": sec.Version, "value": sec.Value})
}

// ImportSecrets 는 설치 이전(env 주입) 비밀을 저장소로 옮긴다: "default/guard-secret=ATLAS_GUARD_SECRET,…".
// 이미 있으면 건너뛴다(저장소가 정본). 값은 로그에 남기지 않는다.
func ImportSecrets(c context.Context, st secrets.Store, spec string, getenv func(string) string) (imported []string, err error) {
	for _, kv := range strings.Split(spec, ",") {
		target, envName, ok := strings.Cut(strings.TrimSpace(kv), "=")
		org, name, ok2 := strings.Cut(target, "/")
		if !ok || !ok2 {
			continue
		}
		v := getenv(envName)
		if v == "" || strings.Contains(v, "CHANGE_ME") {
			continue
		}
		if _, err := st.Get(c, secretPath(org, name)); err == nil {
			continue
		}
		if _, err := st.Put(c, secretPath(org, name), v); err != nil {
			return imported, err
		}
		imported = append(imported, target)
	}
	return imported, nil
}
