package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"atlas-manager/internal/iam"
	"atlas-manager/internal/netguard"
	"atlas-manager/internal/store"
)

type svcSeen struct {
	hits  int
	query url.Values
	body  map[string]any
	hdr   http.Header
}

func svcFront(t *testing.T, f *authFixture, names ...string) (*svcSeen, func(method, path, key, body string, hdr ...string) int) {
	t.Helper()
	seen := &svcSeen{}
	svc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen.hits, seen.query, seen.hdr, seen.body = seen.hits+1, r.URL.Query(), r.Header, nil
		_ = json.Unmarshal(b, &seen.body)
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(svc.Close)
	u, _ := url.Parse(svc.URL)
	f.s.Services = map[string]*url.URL{}
	for _, n := range names {
		f.s.Services[n] = u
	}
	front := httptest.NewServer(f.s.Router())
	t.Cleanup(front.Close)
	return seen, func(method, path, key, body string, hdr ...string) int {
		t.Helper()
		req, err := http.NewRequest(method, front.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
}

// 프록시가 tenant 를 정한다 — 반복 query·경로·본문·헤더 어느 쪽으로도 다른 조직을 가리킬 수 없다.
func TestSvcProxySetsTenantAuthoritatively(t *testing.T) {
	f := newAuthServer(t)
	seen, call := svcFront(t, f, "gr", "rpt", "ev")
	ro, adm := f.key["acme-ro"], f.key["acme-admin"]
	for _, p := range []string{"/svc/gr/v1/x?tenant=acme&tenant=beta", "/svc/gr/v1/x?tenant=&tenant=beta", "/svc/gr/v1/x?org=acme&org=beta", "/svc/gr/v1/x?ten%61nt=beta",
		"/svc/gr/v1/guard/policies/beta", "/svc/rpt/v1/plans/beta/default"} {
		if code := call("GET", p, ro, ""); code != 403 {
			t.Errorf("%s = %d, want 403", p, code)
		}
	}
	for _, p := range []string{"/svc/gr/v1/x?tenant=acme;tenant=beta", "/svc/gr/v1/x?tenant=beta&x=%zz"} {
		if code := call("GET", p, ro, ""); code != 400 {
			t.Errorf("%s = %d, want 400", p, code)
		}
	}
	for _, tc := range []struct{ body, ct string }{{`{"tenant":"beta"}`, "text/plain"}, {`{"tenant":"acme","tenant":"beta"}`, "application/json"}, {`{"org":"beta"}`, "application/vnd.x+json"},
		{`{"tenant":["beta"]}`, "application/json"}, {`{"events":[{"tenant":"acme"},{"tenant":"beta"}]}`, "application/json"}} {
		if code := call("POST", "/svc/rpt/v1/x", adm, tc.body, "Content-Type", tc.ct); code != 403 {
			t.Errorf("%s (%s) = %d, want 403", tc.body, tc.ct, code)
		}
	}
	if code := call("POST", "/svc/rpt/v1/x", adm, `{"tenant":"acme"`); code != 400 {
		t.Errorf("broken json = %d", code)
	}
	if code := call("POST", "/svc/rpt/v1/x", adm, `{"a":"`+strings.Repeat("x", 8<<20)+`"}`); code != 413 {
		t.Errorf("oversized = %d", code)
	}
	if seen.hits != 0 {
		t.Fatalf("rejected requests reached the service %d times", seen.hits)
	}
	// 생략하면 조직 값을 채우고, 신원·조직 헤더는 호출자 값을 덮어쓴다
	code := call("POST", "/svc/rpt/v1/x?q=1", adm, `{"n":1,"events":[{"meter":"m"}]}`, "X-Atlas-Identity", "forged", "Baggage", "atlas.tenant=beta,k=v")
	if code != 200 || seen.query.Get("q") != "1" || strings.Join(seen.query["tenant"], ",") != "acme" || seen.body["tenant"] != "acme" ||
		seen.body["events"].([]any)[0].(map[string]any)["tenant"] != "acme" || seen.hdr.Get("Baggage") != "k=v,atlas.tenant=acme" {
		t.Fatalf("forced: %d %v %v %v", code, seen.query, seen.body, seen.hdr)
	}
	cl, err := f.s.Signer.Parse(seen.hdr.Get("X-Atlas-Identity"))
	if err != nil || cl.Org != "acme" || cl.Audience[0] != "svc:rpt" || cl.Scope != "pii:reveal" || !strings.HasPrefix(cl.Subject, "apikey:") {
		t.Fatalf("identity: %+v %v", cl, err)
	}
	call("GET", "/svc/ev/v1/x", ro, "")
	if cl, err = f.s.Signer.Parse(seen.hdr.Get("X-Atlas-Identity")); err != nil || cl.Scope != "" {
		t.Fatalf("viewer identity must carry no scope: %+v %v", cl, err)
	}
}

// 내부 주소는 허용 목록 호스트만 배포로 등록할 수 있다.
func TestDeploymentEndpointMustNotBeInternal(t *testing.T) {
	f := newAuthServer(t)
	f.s.Agents = netguard.New(map[string]bool{"agent": true})
	_, a := f.do("POST", "/api/v1/agents", f.key["acme-dev"], manifestJSON)
	id := a["id"].(string)
	for _, ep := range []string{"http://127.0.0.1:8080", "http://169.254.169.254/latest", "http://10.0.0.5:5432", "http://[::1]:80", "http://localhost:9000", "http://u:p@agent:8000"} {
		if w, _ := f.do("POST", "/api/v1/deployments", f.key["acme-dev"], `{"agentId":"`+id+`","endpoint":"`+ep+`"}`); w.Code != 422 {
			t.Errorf("deployment %s = %d, want 422", ep, w.Code)
		}
		if w, _ := f.do("POST", "/api/v1/agents/"+id+"/rollouts", f.key["acme-dev"], `{"endpoint":"`+ep+`","driver":"compose","strategy":"canary","env":"dev"}`); w.Code != 422 {
			t.Errorf("rollout %s = %d, want 422", ep, w.Code)
		}
	}
	if w, _ := f.do("POST", "/api/v1/deployments", f.key["acme-dev"], `{"agentId":"`+id+`","endpoint":"http://agent:8000"}`); w.Code != 201 {
		t.Errorf("allowlisted = %d %s", w.Code, w.Body)
	}
}

// 등록 이후에도 — 이미 저장된 내부 주소, 카드가 가리키는 다른 출처, 리다이렉트로 내부에 닿지 못한다.
func TestA2AProxyDoesNotReachInternalTargets(t *testing.T) {
	f := newAuthServer(t)
	hits := 0
	inner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits++; _, _ = w.Write([]byte(`{}`)) }))
	defer inner.Close()
	agentHits := 0
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agentHits++
		if strings.Contains(r.Header.Get("Baggage"), "redirect=1") {
			http.Redirect(w, r, inner.URL, http.StatusTemporaryRedirect)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer agent.Close()
	id := readyAgent(t, f, agent.URL)
	send := func(method string, hdr ...string) int {
		w, _ := f.do("POST", "/api/v1/agents/"+id+"/a2a", f.key["acme-dev"], `{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":{}}`, hdr...)
		return w.Code
	}
	card := `{"supportedInterfaces":[{"protocolBinding":"JSONRPC","url":"` + inner.URL + `/a2a"}]}`
	f.s.DB.Model(&store.Deployment{}).Where("agent_id = ?", id).Update("card", card)
	if code := send("GetTask"); code != 200 || hits != 0 || agentHits != 1 {
		t.Fatalf("card target: %d inner=%d agent=%d", code, hits, agentHits)
	}
	for _, m := range []string{"GetTask", "SendStreamingMessage"} {
		if send(m, "baggage", "redirect=1"); hits != 0 {
			t.Fatalf("%s followed a redirect to an internal address", m)
		}
	}
	f.s.Agents = netguard.New(nil) // 허용 목록에 없던 시절 저장된 배포
	for _, m := range []string{"GetTask", "SendStreamingMessage"} {
		if code := send(m); code != 502 {
			t.Fatalf("stored internal endpoint (%s) = %d", m, code)
		}
	}
}

// 공용 에이전트가 다른 조직의 런을 승인 요청해도 그 조직 승인함에 보이고, 결정이 에이전트로 돌아간다.
// 런을 시작한 사람은 자기 요청을 승인할 수 없다.
func TestSharedAgentApprovalReachesRunOrg(t *testing.T) {
	f := newAuthServer(t)
	var auth string
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"task":{"status":{"state":"TASK_STATE_WORKING"}}}}`))
	}))
	defer agent.Close()
	id := readyAgent(t, f, agent.URL) // acme = 공용 에이전트를 등록한 플랫폼 조직 역할
	service, _, _, _ := iam.NewAPIKey("test")
	if _, err := BootstrapAPIKey(f.s.DB, service, "acme", "read agents:write "+SharedAgentScope); err != nil {
		t.Fatal(err)
	}
	token := func(key string) string {
		t.Helper()
		w, out := f.do("POST", "/api/v1/agents/"+id+"/token", key, "")
		if w.Code != 200 {
			t.Fatalf("token = %d %s", w.Code, w.Body)
		}
		return out["token"].(string)
	}
	shared, own := token(service), token(f.key["acme-dev"])
	body := func(requester string) string {
		return `{"source":"loop","sourceRef":"t-1","agentId":"` + id + `","action":"payments.refund","riskLevel":"high","payload":{"action_preview":{"human_summary":"x"}},"requester":"` + requester + `"}`
	}
	if w, _ := f.do("POST", "/api/v1/approvals?org=beta", own, body("")); w.Code != 404 {
		t.Fatalf("customer agent must stay in its org = %d", w.Code)
	}
	if w, _ := f.do("POST", "/api/v1/approvals?org=ghost", shared, body("")); w.Code != 404 {
		t.Fatalf("unknown org = %d", w.Code)
	}
	starterKey, prefix, salt, hash := iam.NewAPIKey("test")
	now := time.Now().UTC()
	starter := store.APIKey{ID: iam.ULID(), OrgID: "beta", Prefix: prefix, Hash: hash, Salt: salt, Name: "starter", Owner: "u", Scopes: "read svc a2a:invoke", ExpiresAt: now.Add(time.Hour), CreatedAt: now}
	f.s.DB.Create(&starter)
	w, ap := f.do("POST", "/api/v1/approvals?org=beta", shared, body("apikey:"+starter.ID))
	if w.Code != 201 || ap["org"] != "beta" {
		t.Fatalf("shared agent request = %d %s", w.Code, w.Body)
	}
	aid := ap["id"].(string)
	if _, l := f.do("GET", "/api/v1/approvals?status=pending", f.key["beta-dev"], ""); len(l["items"].([]any)) != 1 {
		t.Fatalf("inbox of the run's org: %v", l)
	}
	if w, _ := f.do("GET", "/api/v1/approvals/"+aid+"?org=beta", shared, ""); w.Code != 200 {
		t.Fatalf("shared agent reads its own request = %d", w.Code)
	}
	if w, out := f.do("POST", "/api/v1/approvals/"+aid+"/decision", starterKey, `{"decision":"approve"}`); w.Code != 403 || out["error"] != "self_approval" {
		t.Fatalf("starter approves own run = %d %v", w.Code, out)
	}
	approver, _, _, _ := iam.NewAPIKey("test")
	if _, err := BootstrapAPIKey(f.s.DB, approver, "beta", "read svc"); err != nil {
		t.Fatal(err)
	}
	w, out := f.do("POST", "/api/v1/approvals/"+aid+"/decision", approver, `{"decision":"approve"}`)
	if w.Code != 200 || out["callbackResult"] != "TASK_STATE_WORKING" {
		t.Fatalf("decide = %d %v", w.Code, out)
	}
	cl, err := f.s.Signer.Parse(strings.TrimPrefix(auth, "Bearer "))
	if err != nil || cl.Subject != "approval:"+aid || cl.Org != "beta" {
		t.Fatalf("callback token: %+v %v", cl, err)
	}
	// 사람·키가 올린 요청의 requester 는 본인이다 (본문 값 무시)
	if _, mine := f.do("POST", "/api/v1/approvals", f.key["acme-dev"], body("someone-else")); !strings.HasPrefix(mine["requester"].(string), "apikey:") {
		t.Fatalf("requester spoofed: %v", mine)
	}
	// 공용 범위는 API 로 발급할 수 없다
	if w, _ := f.do("POST", "/api/v1/orgs/acme/apikeys", f.key["acme-admin"], `{"name":"k","scopes":"read `+SharedAgentScope+`","expiresInDays":1}`); w.Code != 400 {
		t.Fatalf("issue shared scope = %d", w.Code)
	}
}
