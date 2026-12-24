#!/bin/sh
# 커밋된 개발용 고정 토큰(.env.local)은 공개 값 — loopback 이 아닌 주소에 그대로 게시하지 않는다.
# 사용: scripts/check-dev-tokens.sh <env 파일>   (알고도 쓰려면 ALLOW_DEV_TOKENS=1)
set -eu
envfile="$1"
bind="${BIND_HOST:-}"
if [ -z "$bind" ]; then
  bind=$(sed -n 's/^BIND_HOST=//p' "$envfile")
fi
case "${bind:-127.0.0.1}" in
  127.*|localhost|::1|"[::1]") exit 0 ;;
esac
if [ "${ALLOW_DEV_TOKENS:-}" = 1 ]; then
  exit 0
fi
names=$(sed -nE 's/^([A-Z0-9_]+)=(local-|sk-atlas-local|atl_local_).*/\1/p' "$envfile" | tr '\n' ' ')
if [ -n "$names" ]; then
  echo "FAIL: BIND_HOST=$bind 인데 $envfile 에 공개된 개발용 토큰이 남음 — 새 값으로 바꾸거나 ALLOW_DEV_TOKENS=1: $names" >&2
  exit 1
fi
