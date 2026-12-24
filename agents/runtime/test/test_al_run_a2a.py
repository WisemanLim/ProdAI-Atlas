"""AL-RUN A2A 표면 — loop.run · HITL(INPUT_REQUIRED → approve) · /runs 조회 · 이벤트 SSE."""
import json

import pytest
from fastapi.testclient import TestClient
from loop_fakes import ScriptGateway

from atlas_agent_core import create_app
from units import al_run
from units.al_run.clients import PlannerClient


@pytest.fixture(scope="module")
def run_client(client):
    from app import db
    app = create_app(al_run.agent, engine=db.engine, public_url="http://al-run:8000", env="test")
    with TestClient(app) as c:
        yield c


@pytest.fixture(autouse=True)
def fake_clients(monkeypatch):
    monkeypatch.setattr(al_run.clients, "from_env", lambda: (ScriptGateway(), PlannerClient(None)))


def send(c, data=None, text=None, task_id=None, tenant="org-r", headers=None):
    parts = [{"data": data}] if data is not None else [{"text": text}]
    msg = {"role": "ROLE_USER", "parts": parts, **({"taskId": task_id} if task_id else {})}
    return c.post("/a2a", json={"jsonrpc": "2.0", "id": 1, "method": "SendMessage", "params": {"tenant": tenant, "message": msg}},
                  headers=headers).json()


def test_card_lists_run_skills(run_client):
    card = run_client.get("/.well-known/agent-card.json").json()
    assert [s["id"] for s in card["skills"]] == ["loop.run", "loop.resume"]


def test_loop_run_goal_verified(run_client):
    task = send(run_client, {"goal": 'atlas_calc({"expr":"2+3"}) 로 계산', "dod": [{"type": "test", "spec": "contains:5"}]})["result"]["task"]
    res = task["artifacts"][0]["parts"][0]["data"]
    assert task["status"]["state"] == "TASK_STATE_COMPLETED" and res["reason"] == "GOAL_VERIFIED" and res["output"] == "[mock:final] 5"
    run = run_client.get(f"/runs/{task['id']}", params={"tenant": "org-r"}).json()
    assert run["status"] == "success" and run["result"]["turns"] == 1


def test_hitl_over_a2a_and_event_stream(run_client):
    first = send(run_client, {"goal": "atlas_delete_all 로 정리"})["result"]["task"]
    assert first["status"]["state"] == "TASK_STATE_INPUT_REQUIRED"
    assert "atlas_delete_all" in first["status"]["message"]["parts"][0]["text"]
    done = send(run_client, {"approval": "approve"}, task_id=first["id"])["result"]["task"]
    assert done["status"]["state"] == "TASK_STATE_COMPLETED"
    assert done["artifacts"][0]["parts"][0]["data"]["reason"] == "END_TURN"
    sse = run_client.get(f"/runs/{first['id']}/events", params={"tenant": "org-r"}).text
    kinds = [line.split(": ", 1)[1] for line in sse.splitlines() if line.startswith("event: ")]
    assert kinds[0] == "plan" and "hitl" in kinds and kinds[-1] == "exit" and kinds.count("exit") == 2  # pending + 최종


def test_tenant_isolation_of_runs(run_client):
    task = send(run_client, {"goal": "인사"}, tenant="org-x")["result"]["task"]
    assert run_client.get(f"/runs/{task['id']}", params={"tenant": "org-y"}).status_code == 404


def test_loop_resume_skill_requires_checkpoint(run_client):
    body = {"jsonrpc": "2.0", "id": 1, "method": "SendMessage",
            "params": {"metadata": {"skill": "loop.resume"}, "message": {"parts": [{"data": {"run_id": "missing"}}]}}}
    task = run_client.post("/a2a", json=body).json()["result"]["task"]
    assert task["status"]["state"] == "TASK_STATE_FAILED" and "체크포인트 없음" in task["status"]["message"]["parts"][0]["text"]


def test_list_runs_by_tenant(run_client):
    send(run_client, {"goal": "목록용 목표"}, tenant="org-list")
    items = run_client.get("/runs", params={"tenant": "org-list"}).json()["items"]
    assert items and items[0]["status"] == "success" and run_client.get("/runs", params={"tenant": "org-none"}).json()["items"] == []


@pytest.fixture
def inbox(monkeypatch, manager):
    """Manager 승인함 흉내 — 올라온 요청을 모으고 status 로 등록 실패를 만든다."""
    import httpx

    class Inbox:
        status, seen = 201, []

        def posted(self, suffix):
            return [json.loads(b) for u, b in self.seen if u.split("?")[0].endswith(suffix)]

        def decide(self, approval_id, org, agent="ag-run"):
            return {"authorization": "Bearer " + manager.token(org, f"agent:{agent}", sub=f"approval:{approval_id}")}

        def as_user(self, org, sub):
            return {"authorization": "Bearer " + manager.token(org, "agent:ag-run", sub=sub)}
    box = Inbox()
    box.seen = []

    def handler(req: httpx.Request) -> httpx.Response:
        box.seen.append((str(req.url), req.content))
        return httpx.Response(box.status, json={"id": f"ap-{len(box.posted('/approvals'))}"})
    monkeypatch.setattr(al_run, "_http", lambda **kw: httpx.AsyncClient(transport=httpx.MockTransport(handler), **kw))
    monkeypatch.setattr(al_run, "FILE_BACKOFF_S", (0, 0), raising=False)
    monkeypatch.delenv("ATLAS_MANAGER_TOKEN", raising=False)   # 컨테이너 env — 토큰 발급 없이(개발 모드) 호출
    monkeypatch.setitem(al_run.agent.resources, "manager_url", "http://manager:8080")
    monkeypatch.setitem(al_run.agent.resources, "registration", {"agent_id": "ag-run", "registered": True})
    return box


@pytest.fixture
def managed(client, inbox):
    from app import db
    with TestClient(create_app(al_run.agent, engine=db.engine, public_url="http://al-run:8000", env="test")) as c:
        yield c


def test_hitl_posts_to_approval_inbox_and_resumes_with_edits(managed, inbox):
    from units.al_run.engine import _apply_edits
    first = send(managed, {"goal": "atlas_delete_all 로 정리"}, tenant="org-h")["result"]["task"]
    assert first["status"]["state"] == "TASK_STATE_INPUT_REQUIRED"
    url, body = inbox.seen[0]
    req = json.loads(body)
    assert url.startswith("http://manager:8080/api/v1/approvals?org=org-h") and req["sourceRef"] == first["id"] and req["agentId"] == "ag-run"
    assert req["source"] == "loop" and "atlas_delete_all" in req["action"] and req["payload"]["calls"]
    done = send(managed, {"approval": "approve", "edited_arguments": {"scope": "tmp-only"}}, task_id=first["id"], tenant="org-h",
                headers=inbox.decide("ap-1", "org-h"))["result"]["task"]
    assert done["status"]["state"] == "TASK_STATE_COMPLETED"
    sse = managed.get(f"/runs/{first['id']}/events", params={"tenant": "org-h"}).text
    assert "event: hitl_edit" in sse
    # 다중 호출: {call_id: args} · 단일: args 그대로
    p = {"calls": [{"id": "a", "function": {"arguments": "{}"}}, {"id": "b", "function": {"arguments": "{}"}}]}
    p["all_calls"] = p["calls"]
    _apply_edits(p, {"b": {"x": 1}})
    assert p["calls"][0]["function"]["arguments"] == "{}" and json.loads(p["calls"][1]["function"]["arguments"]) == {"x": 1}


def test_requester_cannot_approve_own_run(managed, inbox):
    alice = inbox.as_user("org-s", "alice")
    first = send(managed, {"goal": "atlas_delete_all 로 정리"}, tenant="org-s", headers=alice)["result"]["task"]
    assert inbox.posted("/approvals")[0]["requester"] == "alice"                       # 본인 승인 금지가 사람에게 걸린다
    other = send(managed, {"goal": "atlas_delete_all 로 정리"}, tenant="org-s", headers=alice)["result"]["task"]   # ap-2
    pending = "TASK_STATE_INPUT_REQUIRED"
    for h in ({}, alice, inbox.decide("ap-2", "org-s"), inbox.decide("ap-1", "org-s", agent="other")):   # 무토큰 · 요청자 · 다른 요청의 승인 · 다른 에이전트용
        r = send(managed, {"approval": "approve", "edited_arguments": {"scope": "all"}}, task_id=first["id"], tenant="org-s", headers=h)
        assert r["result"]["task"]["status"]["state"] == pending
        body = {"tenant": "org-s", "metadata": {"skill": "loop.resume"},
                "message": {"parts": [{"data": {"run_id": first["id"], "approval": "approve"}}]}}
        r = managed.post("/a2a", json={"jsonrpc": "2.0", "id": 1, "method": "SendMessage", "params": body}, headers=h).json()
        assert r["result"]["task"]["status"]["state"] == pending
    assert inbox.posted("/withdraw") == [] and len(inbox.posted("/approvals")) == 2     # 무시된 승인이 요청을 거두거나 다시 올리지 않는다
    assert "hitl_edit" not in managed.get(f"/runs/{first['id']}/events", params={"tenant": "org-s", "follow": False}).text
    done = send(managed, {"approval": "approve"}, task_id=first["id"], tenant="org-s", headers=inbox.decide("ap-1", "org-s"))["result"]["task"]
    assert done["status"]["state"] == "TASK_STATE_COMPLETED"
    denied = send(managed, {"approval": "deny"}, task_id=other["id"], tenant="org-s", headers=alice)["result"]["task"]   # 거부는 요청자도
    assert denied["artifacts"][0]["parts"][0]["data"]["reason"] == "HITL_DENIED"
    assert inbox.posted("/withdraw") == [{"sourceRef": other["id"], "agentId": "ag-run"}]


@pytest.mark.parametrize("status,tries", [(403, 1), (503, 3)])
def test_run_fails_when_approval_cannot_be_filed(managed, inbox, status, tries):
    inbox.status = status
    task = send(managed, {"goal": "atlas_delete_all 로 정리"}, tenant="org-f")["result"]["task"]
    assert task["status"]["state"] == "TASK_STATE_FAILED" and "승인 요청 등록 실패" in task["status"]["message"]["parts"][0]["text"]
    assert len(inbox.posted("/approvals")) == tries
    assert managed.get(f"/runs/{task['id']}", params={"tenant": "org-f"}).json()["status"] == "failed"
