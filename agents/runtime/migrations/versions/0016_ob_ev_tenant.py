"""OB·EV 정의와 실행에 조직(tenant) 열 — 기존 행은 default 조직.

Revision ID: 0016
Revises: 0015
"""
import sqlalchemy as sa
from alembic import op

revision = "0016"
down_revision = "0015"
branch_labels = None
depends_on = None

TABLES = ("ob_slos", "ob_alert_rules", "ob_alert_events", "ev_datasets", "ev_runs")
NAMING = {"uq": "uq_%(table_name)s_%(column_0_name)s"}   # SQLite 는 0006 의 UNIQUE(name) 에 이름이 없다
JUDGE = "name, version, mode, rubric_md, instructions, model, jury, threshold, calibration, created_at"


def judge_table(name: str, *key: str) -> None:
    cols = [sa.Column("tenant", sa.String(128), nullable=False)] if "tenant" in key else []
    op.create_table(name, *cols, sa.Column("name", sa.String(128), nullable=False), sa.Column("version", sa.Integer(), nullable=False),
                    sa.Column("mode", sa.String(16), nullable=False), sa.Column("rubric_md", sa.Text(), nullable=False),
                    sa.Column("instructions", sa.Text(), nullable=False), sa.Column("model", sa.String(128), nullable=False),
                    sa.Column("jury", sa.JSON(), nullable=False), sa.Column("threshold", sa.Float(), nullable=False),
                    sa.Column("calibration", sa.JSON(), nullable=True), sa.Column("created_at", sa.DateTime(timezone=True), nullable=False),
                    sa.PrimaryKeyConstraint(*key, name=f"pk_ev_judges_{len(key)}"))


def unique_name() -> str:
    found = [u["name"] for u in sa.inspect(op.get_bind()).get_unique_constraints("ev_datasets") if u["column_names"] == ["name"]]
    return (found and found[0]) or "uq_ev_datasets_name"


def upgrade() -> None:
    for t in TABLES:
        op.add_column(t, sa.Column("tenant", sa.String(128), nullable=False, server_default="default"))
    old = unique_name()
    with op.batch_alter_table("ev_datasets", naming_convention=NAMING) as b:
        b.drop_constraint(old, type_="unique")
        b.create_unique_constraint("uq_ev_datasets_tenant_name", ["tenant", "name"])
    judge_table("ev_judges_new", "tenant", "name", "version")
    op.execute(f"INSERT INTO ev_judges_new (tenant, {JUDGE}) SELECT 'default', {JUDGE} FROM ev_judges")
    # 다른 조직의 온라인 규칙이 쓰던 judge 는 그 조직에도 사본을 둔다 — 규칙이 계속 돈다
    op.execute(f"INSERT INTO ev_judges_new (tenant, {JUDGE}) SELECT r.tenant, {', '.join('j.' + c for c in JUDGE.split(', '))} "
               "FROM ev_judges j JOIN (SELECT DISTINCT tenant, judge FROM ev_online_rules WHERE tenant <> 'default') r ON r.judge = j.name")
    op.drop_table("ev_judges")
    op.rename_table("ev_judges_new", "ev_judges")


def downgrade() -> None:
    judge_table("ev_judges_new", "name", "version")
    op.execute(f"INSERT INTO ev_judges_new ({JUDGE}) SELECT {JUDGE} FROM ev_judges WHERE tenant = 'default'")
    op.drop_table("ev_judges")
    op.rename_table("ev_judges_new", "ev_judges")
    with op.batch_alter_table("ev_datasets") as b:   # 조직 간 이름이 겹치면 실패한다 — 먼저 정리해야 한다
        b.drop_constraint("uq_ev_datasets_tenant_name", type_="unique")
        b.create_unique_constraint("uq_ev_datasets_name", ["name"])
    for t in TABLES:
        with op.batch_alter_table(t) as b:
            b.drop_column("tenant")
