# prodai-atlas — 루트 통합 스택 (manager + gateway + agent-al-plan + console + redis + nats [+ db])
# 각 서비스(apps/manager, agents/runtime)는 자기 디렉터리에서 단독 실행도 가능 (PRD §1.3 독립 배포).
# 모드: local(SQLite, 서비스별 볼륨) | prod(postgres 공유) — 실행은 docker compose 전용. make help
PROJECT     := prodai-atlas
APP_SVC     ?= manager
TEST        ?= go test ./...
# manager: goose 내장 마이그레이션 (local=go run, prod=runtime 바이너리). agent-*: MIGRATE='alembic upgrade head'
MIGRATE     ?= $(if $(filter prod,$(ENV)),/server -migrate,go run ./cmd/server -migrate)
SEED        ?= echo "TODO: 시드 명령을 implement 단계에서 설정"
SQLITE_PATH := /app/data/app.db
DB_ENGINE   := postgres
DB_PING     := pg_isready -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"
DB_SHELL    := psql -U "$$POSTGRES_USER" -d "$$POSTGRES_DB"

.PHONY: test-all mcp-seed guard-redteam eval eval-seed
SUITE ?= evals/planner-smoke.yaml
eval-seed:  ## 예제 골든셋(evals/planner-golden.jsonl) 업로드·승인·버전 스냅샷 (ENV=local|prod)
	$(DC) exec -T agent-ev python -m units.ev.cli seed --dataset planner-golden --file evals/planner-golden.jsonl --approve --snapshot \
	  --input-schema '{"type":"object","required":["goal"],"properties":{"goal":{"type":"string"}}}'
eval:  ## 회귀 스위트 실행 — exit 0 통과 · 100 게이트 실패 · 2 오류 (SUITE=…)
	$(DC) exec -T agent-ev python -m units.ev.cli run --suite $(SUITE) --ci

guard-redteam:  ## 가드레일 레드팀 회귀 (ASR·FPR 기준 초과 시 실패, FR-GR-JB-07)
	$(DC_local) run --rm --no-deps --entrypoint sh agent-gr -c 'python -m units.gr_jb.redteam'

mcp-seed:  ## MCP-REG 에 데모·Manager API MCP 서버 등록·승인 + 허용목록(default) (ENV=local|prod)
	$(DC) exec -T agent-mcp-reg python -m units.mcp_reg.seed

test-all:  ## 전 서비스 테스트 (manager · gateway · agent-al-plan · console)
	$(MAKE) test APP_SVC=manager       TEST='go test ./...'
	$(MAKE) test APP_SVC=gateway       TEST='go test ./...'
	$(MAKE) test APP_SVC=agent-al-plan TEST='pytest -q'
	$(MAKE) test APP_SVC=console       TEST='pnpm install --silent && pnpm test'

## ===== wds 공통 타겟 / common targets (docker compose 전용 · 모드 = local | prod) =====
# local : docker-compose.yml + docker-compose.local.yml + .env.local  (SQLite, 소스 바인드/핫리로드, dev 스테이지)
# prod  : docker-compose.yml + docker-compose.prod.yml  + .env.prod   (DB_ENGINE 의 RDBMS 컨테이너, runtime 스테이지)
# compose/*.yml (scaffold --extras) 은 두 모드에 자동 포함된다.
ENV   ?= local
MODES := local prod
SVC   ?=
EXTRA_FILES := $(foreach f,$(sort $(wildcard compose/*.yml)),-f $(f))
DC_local := docker compose -p $(PROJECT)-local -f docker-compose.yml -f docker-compose.local.yml $(EXTRA_FILES) --env-file .env.local
DC_prod  := docker compose -p $(PROJECT)-prod  -f docker-compose.yml -f docker-compose.prod.yml  $(EXTRA_FILES) --env-file .env.prod
DC = $(DC_$(ENV))

.PHONY: help preflight test shell deploy db-ping db-shell db-migrate db-seed db-reset db-fresh \
        $(foreach m,$(MODES),$(m)-all $(m)-build $(m)-logs $(m)-stop $(m)-restart $(m)-ps)

help:  ## 타겟 목록 / list targets
	@grep -hE '^[a-z][a-zA-Z%_-]*:.*## ' $(MAKEFILE_LIST) | sed -E 's/:[^#]*##/\t/' | awk -F'\t' '{printf "  %-14s %s\n", $$1, $$2}'
	@echo "  <mode>-all     [local|prod] 전체 스택 기동 (이미지 없으면 빌드)"
	@echo "  <mode>-build   [local|prod] 이미지 재빌드 후 기동"
	@echo "  <mode>-logs    [local|prod] 로그 추적 (SVC=<service>)"
	@echo "  <mode>-stop    [local|prod] 컨테이너 정리 (볼륨 유지)"
	@echo "  <mode>-restart [local|prod] 재기동 (SVC=<service>)"
	@echo "  <mode>-ps      [local|prod] 컨테이너 상태"
	@echo "  db-* 는 ENV=local|prod (기본 local). 예) make db-migrate ENV=prod"

preflight:  ## Docker·Compose v2·환경 파일 점검 / check docker, compose v2, env files
	@command -v docker >/dev/null 2>&1 || { echo "FAIL: Docker 미설치 / not installed"; exit 1; }
	@docker compose version >/dev/null 2>&1 || { echo "FAIL: docker compose v2 필요 / required"; exit 1; }
	@docker info >/dev/null 2>&1 || { echo "FAIL: Docker 데몬 미기동 / daemon not running"; exit 1; }
	@for f in .env.local .env.prod; do [ -f $$f ] || { echo "FAIL: $$f 없음 — cp .env.example $$f"; exit 1; }; done
	@grep -q 'CHANGE_ME' .env.prod && echo "WARN: .env.prod 에 CHANGE_ME placeholder — 실제 배포 전 Secret Manager 로 주입" || true
	@$(DC_local) config -q && $(DC_prod) config -q && echo "=== Preflight OK (DB_ENGINE local=sqlite, prod=$(DB_ENGINE)) ==="

## --- 모드별 수명주기 / lifecycle per mode ---
$(MODES:%=%-all): %-all:
	@ALLOW_DEV_TOKENS=$(ALLOW_DEV_TOKENS) sh scripts/check-dev-tokens.sh .env.$*
	$(DC_$*) up -d
$(MODES:%=%-build): %-build:
	@ALLOW_DEV_TOKENS=$(ALLOW_DEV_TOKENS) sh scripts/check-dev-tokens.sh .env.$*
	$(DC_$*) up -d --build
$(MODES:%=%-logs): %-logs:
	$(DC_$*) logs -f $(SVC)
$(MODES:%=%-stop): %-stop:
	$(DC_$*) down --remove-orphans
$(MODES:%=%-restart): %-restart:
	$(DC_$*) restart $(SVC)
$(MODES:%=%-ps): %-ps:
	$(DC_$*) ps

## --- 공통 / common ---
test:   ## local dev 컨테이너에서 테스트 실행
	$(DC_local) run --rm --no-deps --entrypoint sh $(APP_SVC) -c '$(TEST)'
shell:  ## 앱 컨테이너 셸 (ENV=local|prod)
	$(DC) exec $(APP_SVC) sh
deploy: ## prod 모드 롤아웃 (대상 호스트에서 실행 — 이미지 재빌드 + 재기동)
	@grep -q 'CHANGE_ME' .env.prod && { echo "FAIL: .env.prod 에 CHANGE_ME — 시크릿 주입 후 배포"; exit 1; } || true
	$(DC_prod) up -d --build --remove-orphans

## --- DB (ENV=local|prod, 기본 local) ---
db-ping:     ## DB 연결 확인 (local=SQLite 경로 · prod=DB 컨테이너 헬스)
ifeq ($(ENV),prod)
ifeq ($(DB_ENGINE),sqlite)
	$(DC_prod) run --rm --no-deps --entrypoint sh $(APP_SVC) -c 'mkdir -p $(dir $(SQLITE_PATH)) && echo "sqlite OK: $(SQLITE_PATH)"'
else
	$(DC_prod) exec -T db sh -c '$(DB_PING)' && echo "$(DB_ENGINE) OK"
endif
else
	$(DC_local) run --rm --no-deps --entrypoint sh $(APP_SVC) -c 'mkdir -p $(dir $(SQLITE_PATH)) && echo "sqlite OK: $(SQLITE_PATH)"'
endif
db-shell:    ## DB 클라이언트 접속 (prod RDBMS 전용)
	@[ "$(ENV)" = "prod" ] && [ "$(DB_ENGINE)" != "sqlite" ] || { echo "db-shell 은 ENV=prod + RDBMS 전용 (local SQLite: $(SQLITE_PATH))"; exit 1; }
	$(DC_prod) exec db sh -c '$(DB_SHELL)'
db-migrate:  ## 마이그레이션 적용 (MIGRATE 변수)
	$(DC) run --rm --entrypoint sh $(APP_SVC) -c '$(MIGRATE)'
db-seed:     ## 시드 적재 (SEED 변수)
	$(DC) run --rm --entrypoint sh $(APP_SVC) -c '$(SEED)'
db-reset:    ## [local 전용] SQLite 삭제 + 마이그레이션 — prod 거부
ifeq ($(ENV),prod)
	@echo "prod DB reset 금지 / refused"; exit 1
else
	$(DC_local) run --rm --no-deps --entrypoint sh $(APP_SVC) -c 'rm -f $(SQLITE_PATH)'
	$(MAKE) db-migrate ENV=local
endif
db-fresh: db-reset  ## [local 전용] db-reset + db-seed
	$(MAKE) db-seed ENV=local
