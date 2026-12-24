"""비밀 주입 드라이버 (FR-PLT-SEC-03·08): 에이전트는 매니페스트 spec.secrets[] 에 선언한 비밀만 Manager 비밀 중개로 받는다.

흐름: 서비스 키로 자기 단기 토큰 발급(POST /api/v1/agents/{id}/token) → GET /api/v1/secrets/{name} → 메모리 캐시 +
tmpfs 파일(/run/secrets/atlas/{name}, 0400 — 쓸 수 없으면 /tmp/atlas-secrets) → 5분마다 갱신(회전 반영).
환경변수 비밀은 기본 차단(allowEnvSecrets=false). 예외: ATLAS_ALLOW_ENV_SECRETS=true 이거나 Manager 없이 단독 실행할 때.
"""
from __future__ import annotations

import asyncio
import logging
import os
import time
from pathlib import Path
from typing import Any

import httpx

log = logging.getLogger("atlas.secrets")


class SecretUnavailable(RuntimeError):
    pass


class SecretClient:
    def __init__(self, manager_url: str | None, service_token: str | None, declared: list[str], *,
                 transport: httpx.AsyncBaseTransport | None = None, refresh_s: float = 300.0):
        self.manager = (manager_url or "").rstrip("/")
        self.service = service_token if service_token and "CHANGE_ME" not in service_token else ""
        self.declared, self.transport, self.refresh_s = declared, transport, refresh_s
        self.values: dict[str, tuple[str, int, float]] = {}  # name → (value, version, fetched_at)
        self.agent_id: str | None = None
        self._token: tuple[str, float] | None = None
        self.dir = self._pick_dir()

    @staticmethod
    def _pick_dir() -> Path:
        for d in (Path("/run/secrets/atlas"), Path("/tmp/atlas-secrets")):
            try:
                d.mkdir(parents=True, exist_ok=True, mode=0o700)
                probe = d / ".w"
                probe.write_text("")
                probe.unlink()
                return d
            except OSError:
                continue
        return Path("/tmp")

    @property
    def allow_env(self) -> bool:
        return os.environ.get("ATLAS_ALLOW_ENV_SECRETS", "false").lower() == "true" or not self.manager

    async def _agent_token(self, client: httpx.AsyncClient) -> str:
        if self._token and self._token[1] - time.time() > 60:
            return self._token[0]
        res = await client.post(f"{self.manager}/api/v1/agents/{self.agent_id}/token", headers={"Authorization": f"Bearer {self.service}"})
        res.raise_for_status()
        body = res.json()
        self._token = (body["token"], time.time() + float(body.get("expiresIn", 900)))
        return self._token[0]

    async def fetch(self, name: str) -> str:
        if not (self.manager and self.service and self.agent_id):
            raise SecretUnavailable("Manager·서비스 키·에이전트 등록 필요")
        async with httpx.AsyncClient(timeout=5.0, transport=self.transport) as client:
            tok = await self._agent_token(client)
            res = await client.get(f"{self.manager}/api/v1/secrets/{name}", headers={"Authorization": f"Bearer {tok}"})
            if res.status_code == 401:     # Manager 재시작 등으로 캐시한 단기 토큰이 무효 → 새로 받아 1회 재시도
                self._token = None
                tok = await self._agent_token(client)
                res = await client.get(f"{self.manager}/api/v1/secrets/{name}", headers={"Authorization": f"Bearer {tok}"})
        if res.status_code != 200:
            raise SecretUnavailable(f"{name}: {res.status_code} {res.json().get('error', '') if res.headers.get('content-type', '').startswith('application/json') else ''}")
        body = res.json()
        self.values[name] = (body["value"], int(body.get("version", 0)), time.time())
        path = self.dir / name
        try:  # 파일 주입 — 같은 컨테이너의 보조 프로세스용 (값은 로그에 남기지 않음)
            path.unlink(missing_ok=True)
            fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o400)
            with os.fdopen(fd, "w") as f:
                f.write(body["value"])
        except OSError:
            pass
        return body["value"]

    async def run(self, state: dict[str, Any]) -> None:
        """등록이 끝나 agent_id 가 생기면 선언 비밀을 받고 주기적으로 갱신한다."""
        if not self.declared or not self.manager:
            return
        delay = 1.0
        while True:
            self.agent_id = state.get("agent_id") or self.agent_id
            if self.agent_id:
                ok = True
                for name in self.declared:
                    try:
                        old = self.values.get(name, ("", 0, 0))[1]
                        await self.fetch(name)
                        if old and old != self.values[name][1]:
                            log.info("secret rotated: %s v%s → v%s", name, old, self.values[name][1])
                    except (SecretUnavailable, httpx.HTTPError) as exc:
                        ok = False
                        log.warning("secret fetch failed: %s (%s)", name, exc)
                state["secrets"] = {n: v[1] for n, v in self.values.items()}
                if ok:
                    delay = self.refresh_s
            await asyncio.sleep(delay)
            delay = min(delay * 2, self.refresh_s) if delay < self.refresh_s else self.refresh_s

    def value(self, name: str, env: str | None = None, dev_default: str | None = None) -> str:
        """동기 조회(요청 경로용): 중개로 받은 값 → (허용 시) env → (단독 개발 시) 기본값."""
        if name in self.values:
            return self.values[name][0]
        if self.allow_env:
            if env and os.environ.get(env) and "CHANGE_ME" not in os.environ[env]:
                return os.environ[env]
            if dev_default is not None:
                return dev_default
        raise SecretUnavailable(f"비밀 {name} 아직 없음 (Manager 중개 대기 — 환경변수 비밀은 차단됨)")


client: SecretClient | None = None


def value(name: str, env: str | None = None, dev_default: str | None = None) -> str:
    if client is None:  # SDK 서버 밖(시험·스크립트)
        if env and os.environ.get(env):
            return os.environ[env]
        if dev_default is not None:
            return dev_default
        raise SecretUnavailable(name)
    return client.value(name, env, dev_default)


async def get(name: str, env: str | None = None, dev_default: str | None = None, fresh: bool = False) -> str:
    """비동기 조회: 캐시에 없으면(또는 fresh — 상대가 옛 값을 거부했을 때) 그 자리에서 중개로 받아 온다."""
    if client is not None and (fresh or name not in client.values) and client.manager and client.service:
        client.agent_id = client.agent_id or (client_state or {}).get("agent_id")
        if client.agent_id:
            try:
                return await client.fetch(name)
            except (SecretUnavailable, httpx.HTTPError):
                pass
    return value(name, env, dev_default)


client_state: dict[str, Any] | None = None
