"""조직 경계 — OB·EV 데이터 분리, 서명된 신원만 권한 근거, 기존 행 마이그레이션."""
import asyncio
from pathlib import Path

import httpx
import pytest
from cryptography.hazmat.primitives.asymmetric import ec
from fastapi.testclient import TestClient

from atlas_agent_core import create_app
from units import ev, ob
from units.ob import queries
from units.ob.ch import ClickHouse

SPAN = {"span_id": "a", "parent_span_id": "", "name": "invoke_agent x", "service": "s", "kind": "Server", "start_ns": 1, "duration_ns": 1,
        "status": "Unset", "status_message": "", "attributes": {}, "event_names": [], "event_attributes": []}


@pytest.fixture
def ob_client(client, monkeypatch):
    """trace 는 acme 것뿐인 ClickHouse — 조직을 묻지 않는 조회에는 누구에게나 준다."""
    from app import db
    seen = []

    def handler(req: httpx.Request):
        sql, tenant = req.content.decode(), req.url.params.get("param_tenant")
        seen.append((sql, tenant))
        mine = tenant in (None, "acme")
        if "count() AS n" in sql:
            data = [{"n": 1 if mine else 0}]
        elif "AS bad" in sql:
            data = [{"total": 10 if mine else 0, "bad": 5 if mine else 0}]
        elif "AS span_id" in sql:
            data = [SPAN] if mine else []
        else:
            data = [{"trace_id": "t-acme", "t": "t-acme", "grp": "all", "requests": 7, "error_rate": 0.5}] if mine and "toStartOfMinute" not in sql else []
        return httpx.Response(200, json={"data": data})
    monkeypatch.setattr(ob, "ch", lambda: ClickHouse(url="http://ch", transport=httpx.MockTransport(handler)))
    with TestClient(create_app(ob.agent, engine=db.engine, public_url="http://ob:8000")) as c:
        c.seen = seen
        yield c


def test_ob_traces_are_scoped_to_the_caller_org(ob_client, manager):
    acme, beta = manager.identity("ob", "acme"), manager.identity("ob", "beta")
    get = lambda path, h, **p: ob_client.get(path, headers=h, params=p)
    assert get("/v1/traces/t-acme", acme).status_code == 200 and get("/v1/traces/t-acme", beta).status_code == 404
    assert get("/v1/traces/t-acme/io", beta).status_code == 404
    assert len(get("/v1/traces", acme).json()["items"]) == 1 and get("/v1/traces", beta).json()["items"] == []
    assert get("/v1/sessions/s1", beta).json()["traces"] == [] and get("/v1/costs", beta).json()["items"] == []
    assert get("/v1/dashboards/llm", beta).json()["summary"] == []
    assert ob_client.post("/v1/replay", headers=beta, json={"trace_id": "t-acme"}).status_code == 404
    assert ob_client.post("/v1/erasure", headers=beta, json={"subject": "alice"}).json()["matched"] == 0
    assert not any("ALTER TABLE" in sql for sql, _ in ob_client.seen)
    assert get("/v1/traces", beta, tenant="acme").status_code == 403                       # 다른 조직을 이름으로 지정
    assert ob_client.get("/v1/traces?tenant=beta&tenant=acme", headers=beta).status_code == 400
    assert len(get("/v1/traces", manager.identity("ob", "default", "platform:admin"), tenant="acme").json()["items"]) == 1


def test_ob_slos_and_alerts_are_scoped_to_the_caller_org(ob_client, manager):
    acme, beta = manager.identity("ob", "acme"), manager.identity("ob", "beta")
    slo = ob_client.post("/v1/slos", headers=acme, json={"name": "acme-slo", "kind": "error_rate", "objective": 0.99}).json()
    burn = {"name": "acme-burn", "expr": {"type": "slo_burn", "slo_id": slo["id"], "short": 1, "long": 1}}
    assert ob_client.post("/v1/alerts/rules", headers=beta, json=burn).status_code == 422   # 남의 SLO 로 규칙을 만들 수 없다
    rule = ob_client.post("/v1/alerts/rules", headers=acme, json=burn).json()
    assert slo["id"] not in {x["id"] for x in ob_client.get("/v1/slos", headers=beta).json()["items"]}
    assert ob_client.get(f"/v1/slos/{slo['id']}/status", headers=beta).status_code == 404
    assert ob_client.post("/v1/alerts/evaluate", headers=beta).json()["transitions"] == []  # 남의 규칙을 평가·발송시키지 않는다
    fired = asyncio.run(ob.evaluate_rules())                                                # 주기 평가는 모든 조직, 각자의 trace 로
    assert "acme-burn" in {f["rule"] for f in fired}
    listed = lambda path, h: ob_client.get(path, headers=h).json()["items"]
    assert rule["id"] in {x["id"] for x in listed("/v1/alerts/rules", acme)} and rule["id"] in {x["rule_id"] for x in listed("/v1/alerts/events", acme)}
    assert listed("/v1/alerts/rules", beta) == [] and listed("/v1/alerts/events", beta) == []


@pytest.fixture
def ev_client(client, monkeypatch):
    from app import db
    asked = []

    def handler(req: httpx.Request):
        asked.append((req.url.path, req.url.params.get("tenant")))
        if req.url.path.endswith("/io"):
            return httpx.Response(200, json={"input": "질문", "output": "답", "captured": True})
        if req.url.path.endswith("/v1/traces"):
            return httpx.Response(200, json={"items": [{"trace_id": "t1"}]})
        return httpx.Response(200, json={"choices": [{"message": {"content": '{"verdict": "fail", "score": 0, "critique": "x"}'}}]})
    monkeypatch.setattr(ev, "TRANSPORT", httpx.MockTransport(handler))
    monkeypatch.setenv("ATLAS_EV_CURATOR_TOKEN", "test-curator")
    with TestClient(create_app(ev.agent, engine=db.engine, public_url="http://ev:8000")) as c:
        c.asked = asked
        yield c


def test_ev_data_is_scoped_to_the_caller_org(ev_client, manager):
    acme, beta = manager.identity("ev", "acme"), manager.identity("ev", "beta")
    ds = ev_client.post("/v1/datasets", headers=acme, json={"name": "secret"}).json()
    item = ev_client.post("/v1/datasets/secret/items", headers=acme, json={"input": {"goal": "acme 기밀"}}).json()
    for to in ("in_review", "approved"):
        ev_client.post(f"/v1/items/{item['id']}/transition", json={"to": to}, headers={**acme, "authorization": "Bearer test-curator"})
    ev_client.post("/v1/datasets/secret/versions", headers=acme)
    suite = {"name": "s", "tenant": "acme", "dataset": {"name": "secret"}, "targets": [{"type": "prompt", "model": "m", "template": "{{input.goal}}"}],
             "scorers": [{"type": "contains", "value": "x"}]}                              # 프록시가 넣는 tenant 를 스키마가 받는다
    run = ev_client.post("/v1/runs", headers=acme, json=suite).json()
    ev_client.post("/v1/judges", headers=acme, json={"name": "acme-judge", "rubric_md": "- 포함: 기밀"})
    rule = ev_client.post("/v1/online-rules", headers=acme, json={"name": "r", "filter": 'service = "x"', "judge": "acme-judge", "sample_rate": 1}).json()
    assert rule["tenant"] == "acme" and run["gate"]

    for path in ("/v1/datasets/secret/items", f"/v1/datasets/{ds['id']}/items", "/v1/datasets/secret/versions/1", f"/v1/runs/{run['run_id']}",
                 f"/v1/runs/{run['run_id']}/diff/{run['run_id']}", "/v1/judges/acme-judge"):
        assert ev_client.get(path, headers=acme).status_code == 200, path
        assert ev_client.get(path, headers=beta).status_code == 404, path
    for path in ("/v1/datasets", "/v1/runs", "/v1/judges", "/v1/scores", "/v1/online-rules", "/v1/scorecard"):
        assert ev_client.get(path, headers=acme).json()["items"], path
        assert ev_client.get(path, headers=beta).json()["items"] == [], path
    assert ev_client.patch(f"/v1/items/{item['id']}", headers=beta, json={"tags": ["x"]}).status_code == 404
    assert ev_client.post(f"/v1/items/{item['id']}/transition", headers=beta, json={"to": "retired"}).status_code == 404
    assert ev_client.post("/v1/runs", headers=beta, json=suite).status_code == 404
    assert ev_client.post(f"/v1/online-rules/{rule['id']}/run", headers=beta).status_code == 404
    assert ev_client.post("/v1/datasets", headers=beta, json={"name": "secret"}).status_code == 201   # 이름은 조직마다
    assert ev_client.post("/v1/feedback", headers=beta, json={"trace_id": "t9", "value": "down", "tenant": "acme"}).status_code == 403

    ev_client.asked.clear()
    assert ev_client.post(f"/v1/online-rules/{rule['id']}/run", headers=acme).json()["scored"] == 1
    assert {t for p, t in ev_client.asked if "/traces" in p} == {"acme"}                    # OB 에는 규칙의 조직으로 묻는다


def test_in_network_callers_name_the_tenant(ev_client):
    """신원 없는 내부망 서비스 호출(KB·BL·MKT·Manager 롤아웃)은 tenant 쿼리를 쓴다. 생략 = default."""
    ev_client.post("/v1/datasets", params={"tenant": "gamma"}, json={"name": "g"})
    assert ev_client.get("/v1/datasets/g/items", params={"tenant": "gamma"}).status_code == 200
    assert ev_client.get("/v1/datasets/g/items").status_code == 404


def test_identity_must_be_signed_for_this_service(ob_client, manager):
    forged = manager.identity("ob", "acme", signer=ec.generate_private_key(ec.SECP256R1()))
    for h in (forged, manager.identity("ev", "acme"), {"X-Atlas-Identity": "junk"}):
        assert ob_client.get("/v1/traces", headers=h).status_code == 401


def test_owned_ignores_shared_gateway_key_and_hides_mixed_traces():
    sql = queries.owned("1")
    assert "(ServiceName = 'atlas-gateway', Timestamp)" in sql and "NOT IN ('', 'default', {tenant:String})" in sql


def test_migration_keeps_existing_rows_in_default(tmp_path):
    import sqlalchemy as sa
    from alembic import command
    from alembic.config import Config

    eng = sa.create_engine(f"sqlite:///{tmp_path}/m.db")
    cfg = Config(str(Path(__file__).parent.parent / "alembic.ini"))
    with eng.begin() as conn:
        cfg.attributes["connection"] = conn
        command.upgrade(cfg, "0015")
        conn.execute(sa.text("INSERT INTO ev_datasets (id, name, description, created_at) VALUES ('d1', 'golden', '', '2026-01-01')"))
        conn.execute(sa.text("INSERT INTO ev_judges (name, version, mode, rubric_md, instructions, model, jury, threshold, created_at) "
                             "VALUES ('j', 1, 'binary', 'r', '', 'm', '[]', 0.8, '2026-01-01')"))
        conn.execute(sa.text("INSERT INTO ev_online_rules (id, tenant, name, filter, sample_rate, judge, enabled, created_at) "
                             "VALUES ('r1', 'acme', 'r', 'x', 1, 'j', 1, '2026-01-01')"))
        command.upgrade(cfg, "head")
        assert conn.execute(sa.text("SELECT id, tenant FROM ev_datasets")).all() == [("d1", "default")]
        assert sorted(conn.execute(sa.text("SELECT tenant, name FROM ev_judges")).scalars()) == ["acme", "default"]   # 규칙이 쓰던 judge 는 사본
        conn.execute(sa.text("INSERT INTO ev_datasets (id, tenant, name, description, created_at) VALUES ('d2', 'acme', 'golden', '', '2026-01-01')"))
        conn.execute(sa.text("DELETE FROM ev_datasets WHERE id = 'd2'"))
        command.downgrade(cfg, "0015")
        assert conn.execute(sa.text("SELECT name FROM ev_judges")).scalars().all() == ["j"]
    eng.dispose()
