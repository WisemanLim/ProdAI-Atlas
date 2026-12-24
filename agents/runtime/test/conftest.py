"""시험 공통 — 앱 import 전에 임시 SQLite 로 DATABASE_URL 을 바꾸고 Manager 자가 등록·Gateway·OTLP 내보내기를 끈다."""
import os
import tempfile

_tmp = tempfile.mkdtemp(prefix="atlas-test-")
os.environ["DATABASE_URL"] = f"sqlite:///{_tmp}/test.db"
os.environ["DB_ENGINE"] = "sqlite"
os.environ["ATLAS_MANAGER_URL"] = ""
os.environ.pop("ATLAS_GATEWAY_URL", None)
os.environ.pop("OTEL_EXPORTER_OTLP_ENDPOINT", None)  # 시험은 수집기로 내보내지 않음 (in-memory exporter 사용)

import pytest
from fastapi.testclient import TestClient


@pytest.fixture(scope="session")
def client():
    from app.main import app

    with TestClient(app) as c:  # lifespan → alembic upgrade head
        yield c


@pytest.fixture
def rpc(client):
    def call(method, params=None, rid=1):
        res = client.post("/a2a", json={"jsonrpc": "2.0", "id": rid, "method": method, "params": params or {}})
        assert res.status_code == 200
        return res.json()

    return call


def send(rpc, text, **params):
    msg = {"role": "ROLE_USER", "parts": [{"text": text}], **params.pop("message", {})}
    return rpc("SendMessage", {"message": msg, **params})


@pytest.fixture
def manager(monkeypatch):
    """Manager 가 있는 배포 흉내 — JWKS 를 시험 키로 바꾸고 Manager 가 서명하는 토큰을 만든다."""
    import time

    import jwt
    from cryptography.hazmat.primitives.asymmetric import ec

    from atlas_agent_core import tenancy
    key = ec.generate_private_key(ec.SECP256R1())

    class Jwks:
        def get_signing_key_from_jwt(self, token):
            return type("K", (), {"key": key.public_key()})()
    monkeypatch.setenv("ATLAS_A2A_JWKS_URL", "http://manager.test/.well-known/jwks.json")
    monkeypatch.setattr(tenancy, "_jwks", lambda url: Jwks())
    monkeypatch.setattr(tenancy.jwt, "PyJWKClient", lambda *a, **kw: Jwks())   # 이 뒤에 만드는 앱의 A2A 검증

    class Manager:
        def token(self, org, aud, sub="u1", scope="", signer=key):
            now = int(time.time())
            return jwt.encode({"iss": "atlas-manager", "sub": sub, "aud": [aud], "atlas_org": org, "scope": scope, "iat": now, "exp": now + 60},
                              signer, algorithm="ES256")

        def identity(self, svc, org, scope="", **kw):
            return {"X-Atlas-Org": org, "X-Atlas-Identity": self.token(org, f"svc:{svc}", scope=scope, **kw)}
    return Manager()
