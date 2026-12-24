"""A2A 테넌트 전파 검증 (FR-PLT-TEN-06): Manager 가 ES256 으로 서명한 단기 JWT 의 atlas_org 클레임과 요청 tenant 를 비교한다.
단위 HTTP API 는 Manager /svc 프록시가 붙이는 서명된 신원(X-Atlas-Identity)으로 조직·권한을 정한다 — 요청 값은 권한 근거가 아니다.

ATLAS_A2A_AUTH: off(검사 안 함) · verify(토큰이 있으면 검증 — 기본) · required(토큰 필수)
ATLAS_A2A_JWKS_URL: 기본 {ATLAS_MANAGER_URL}/.well-known/jwks.json
"""
from __future__ import annotations

import asyncio
import functools
import logging
import os
from contextvars import ContextVar
from typing import Any

import jwt
from fastapi import HTTPException, Request
from opentelemetry import trace

log = logging.getLogger("atlas.tenancy")

UNAUTHENTICATED, TENANT_MISMATCH = -32051, -32050  # JSON-RPC 서버 오류 범위 (-32000 ~ -32099)

DEFAULT_TENANT = "default"
IDENTITY_HEADER = "x-atlas-identity"
PLATFORM_ADMIN, PII_REVEAL = "platform:admin", "pii:reveal"   # Manager svc.go 가 역할에서 계산해 scope 로 서명한다

current_tenant: ContextVar[str] = ContextVar("atlas_tenant", default=DEFAULT_TENANT)
current_identity: ContextVar[dict[str, Any] | None] = ContextVar("atlas_identity", default=None)


def jwks_url() -> str | None:
    """Manager 공개키 주소. None = Manager 없는 단독 실행."""
    mgr = os.environ.get("ATLAS_MANAGER_URL", "").rstrip("/")
    return os.environ.get("ATLAS_A2A_JWKS_URL") or (f"{mgr}/.well-known/jwks.json" if mgr else None)


@functools.lru_cache(maxsize=4)
def _jwks(url: str) -> jwt.PyJWKClient:
    return jwt.PyJWKClient(url, cache_keys=True, lifespan=300)


async def manager_claims(token: str) -> dict[str, Any]:
    """Manager 가 서명한 토큰의 클레임. 서명·발급자·만료가 틀리면 jwt.PyJWTError — aud·sub 는 호출자가 확인한다."""
    url = jwks_url()
    if not url:
        raise jwt.InvalidTokenError("JWKS URL 미설정")
    key = await asyncio.to_thread(_jwks(url).get_signing_key_from_jwt, token)
    return jwt.decode(token, key.key, algorithms=["ES256"], issuer="atlas-manager", options={"verify_aud": False, "require": ["exp", "iss", "aud", "sub"]})


async def _identity(request: Request, service: str) -> dict[str, Any] | None:
    token = request.headers.get(IDENTITY_HEADER, "")
    if not token:
        return None
    try:
        claims = await manager_claims(token)
    except jwt.PyJWTError as exc:
        raise HTTPException(401, f"신원 토큰 검증 실패: {exc}") from exc
    if f"svc:{service}" not in ([claims["aud"]] if isinstance(claims["aud"], str) else claims["aud"]):
        raise HTTPException(401, "신원 토큰의 aud 가 이 서비스가 아님")
    return claims


def has_scope(claims: dict[str, Any] | None, scope: str) -> bool:
    return scope in str((claims or {}).get("scope", "")).split()


def tenant_scope(service: str) -> Any:
    """라우터 의존성: 이 요청의 조직을 current_tenant 로 정한다. 프록시 경유(서명된 신원)면 그 조직으로 고정하고,
    신원이 없으면 내부망 서비스 간 호출로 보고 tenant 쿼리를 쓴다."""
    async def scope(request: Request) -> None:
        claims = await _identity(request, service)
        org = str((claims or {}).get("atlas_org") or DEFAULT_TENANT)
        asked = {v for v in request.query_params.getlist("tenant") if v}
        if len(asked) > 1:
            raise HTTPException(400, "tenant 는 하나만")
        tenant = asked.pop() if asked else org
        if claims and tenant != org and not has_scope(claims, PLATFORM_ADMIN):
            raise HTTPException(403, "요청 tenant 와 신원 조직이 다름")
        current_tenant.set(tenant)
        current_identity.set(claims)
        trace.get_current_span().set_attribute("atlas.tenant", tenant)
    return scope


def adopt_tenant(tenant: str | None) -> str:
    """본문의 tenant 를 쓰는 HTTP 엔드포인트용 — 서명된 신원이 있으면 다른 조직을 지정할 수 없다."""
    if tenant and tenant != current_tenant.get():
        claims = current_identity.get()
        if claims and not has_scope(claims, PLATFORM_ADMIN):
            raise HTTPException(403, "요청 tenant 와 신원 조직이 다름")
        current_tenant.set(tenant)
    return current_tenant.get()


def require_scope(service: str, scope: str) -> Any:
    """라우터 의존성: Manager 가 서명한 신원에 scope 가 있어야 통과. Manager 없는 단독 실행은 검사하지 않는다."""
    async def check(request: Request) -> None:
        claims = await _identity(request, service)
        current_identity.set(claims)
        if jwks_url() and not has_scope(claims, scope):
            raise HTTPException(403, f"{scope} 권한 필요 — Manager /svc 프록시로 호출")
    return check


def actor(claimed: str) -> str:
    """감사에 남길 행위자 — 신원이 있으면 요청이 적은 이름 대신 신원."""
    return str((current_identity.get() or {}).get("sub") or claimed)


async def tag_org(request: Request) -> None:
    """프록시가 넣은 조직을 서버 span 에 남긴다 (OB 가 trace 의 조직을 가른다)."""
    if org := request.headers.get("x-atlas-org"):
        trace.get_current_span().set_attribute("atlas.tenant", org)


class TenantAuth:
    def __init__(self, mode: str, jwks_url: str | None, issuer: str = "atlas-manager"):
        self.mode, self.jwks_url, self.issuer = mode, jwks_url, issuer
        self._client = jwt.PyJWKClient(jwks_url, cache_keys=True, lifespan=300) if jwks_url else None

    @classmethod
    def from_env(cls) -> TenantAuth | None:
        mode = os.environ.get("ATLAS_A2A_AUTH", "verify")
        if mode == "off":
            return None
        return cls(mode, jwks_url())

    def _decode(self, token: str) -> dict[str, Any]:
        if self._client is None:
            raise jwt.InvalidTokenError("JWKS URL 미설정")
        key = self._client.get_signing_key_from_jwt(token)
        # aud = agent:{Manager 의 에이전트 id} — 에이전트는 자기 Manager id 를 모를 수 있어 형식만 본다
        claims = jwt.decode(token, key.key, algorithms=["ES256"], issuer=self.issuer, options={"verify_aud": False, "require": ["exp", "iss"]})
        if not str((claims.get("aud") or [""])[0] if isinstance(claims.get("aud"), list) else claims.get("aud", "")).startswith("agent:"):
            raise jwt.InvalidTokenError("aud 형식 오류")
        return claims

    async def check(self, headers: dict[str, str], tenant: str) -> dict[str, Any] | None:
        """통과하면 클레임(없으면 None), 실패하면 (code, message) 를 담은 PermissionError."""
        auth = headers.get("authorization", "")
        token = auth[7:].strip() if auth.lower().startswith("bearer ") else ""
        if not token:
            if self.mode == "required":
                raise PermissionError(UNAUTHENTICATED, "테넌트 토큰 필요 (Manager agent-proxy 경유)")
            return None
        try:
            claims = await asyncio.to_thread(self._decode, token)
        except jwt.PyJWTError as exc:
            raise PermissionError(UNAUTHENTICATED, f"테넌트 토큰 검증 실패: {exc}") from exc
        if claims.get("atlas_org") != tenant:
            span = trace.get_current_span()
            span.add_event("security.tenant_mismatch", {"atlas.tenant": tenant, "atlas.token_org": str(claims.get("atlas_org"))})
            log.warning("security.tenant_mismatch tenant=%s token_org=%s sub=%s", tenant, claims.get("atlas_org"), claims.get("sub"))
            raise PermissionError(TENANT_MISMATCH, "요청 tenant 와 토큰 조직이 다름")
        return claims
