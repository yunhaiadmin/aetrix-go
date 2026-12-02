#!/usr/bin/env bash
# 账本影子库播种（灰度接线 G9b，设计稿 §4.3/§4.4）。
#
# 做什么（长跑第 0 天，一次性）：
# 1. 记录操作流水位 L0（捕获须已开：真实库 go_ledger_shadow=true）；
# 2. pg_dump 生产库（单事务快照）恢复进同实例独立库 aetrix_shadow；
# 3. 立刻清洗影子库外发配置（清单见下方 CLEAN_SQL 注释，硬要求）；
# 4. 打印清洗验收查询结果（token 已空等），供 parent 逐项打勾。
# 首轮重放只喂 L0 之后的操作（L0 及之前的写已包含在快照里）。
#
# 安全形态：**默认 dry-run**——只打印将执行的命令与 SQL，不动任何
# 库；加 --execute 才真跑。清洗 SQL 只连影子库（-d $SHADOW_DB 写死
# 在清洗段），且 SHADOW_DB 与 PROD_DB 同名时直接拒绝执行。
#
# 环境（均可覆盖）：
# PG_EXEC 进 PG 工具的前缀（默认 docker exec -i aetrix-postgres，
# 即生产 compose 的 postgres 容器；工具在容器内跑）
# PGUSER PG 角色（默认 aetrix）
# PROD_DB 生产库名（默认 aetrix）
# SHADOW_DB 影子库名（默认 aetrix_shadow）
# OPS_COUNT_CMD 数操作流行数的命令（默认读 api 容器内共享卷文件）
# SEED_RECORD 播种记录落点（默认 portal/monitoring/ledger-shadow-seed.txt，
# 记 L0 与时刻——长跑第 0 天的起始水位证据）
#
# 用法：
# scripts/ledger-shadow-seed/seed_shadow.sh # dry-run
# scripts/ledger-shadow-seed/seed_shadow.sh --execute # 真跑（parent 审查后）
set -euo pipefail

PG_EXEC=${PG_EXEC:-"docker exec -i aetrix-postgres"}
PGUSER=${PGUSER:-aetrix}
PROD_DB=${PROD_DB:-aetrix}
SHADOW_DB=${SHADOW_DB:-aetrix_shadow}
OPS_COUNT_CMD=${OPS_COUNT_CMD:-"docker exec aetrix-api sh -c 'wc -l < /data/ledger-shadow/ops.jsonl'"}
SEED_RECORD=${SEED_RECORD:-/opt/aetrix-backend-stage/portal/monitoring/ledger-shadow-seed.txt}

EXECUTE=0
[ "${1:-}" = "--execute" ] && EXECUTE=1

if [ "$SHADOW_DB" = "$PROD_DB" ]; then
echo "REFUSED: SHADOW_DB == PROD_DB ($PROD_DB)" >&2
exit 2
fi

psql_prod() { $PG_EXEC psql -U "$PGUSER" -d "$PROD_DB" -v ON_ERROR_STOP=1 "$@";}
psql_shadow() { $PG_EXEC psql -U "$PGUSER" -d "$SHADOW_DB" -v ON_ERROR_STOP=1 "$@";}

run() {
echo "+ $*"
if [ "$EXECUTE" = "1" ]; then
"$@"
fi
}

# ---------------------------------------------------------------------------
# 清洗清单（§4.4 硬要求；biz 履约通知在 handler 内联发送，影子库是生产
# 逐字副本，不清洗则重放一笔购订阅就会真发 TG/邮件通知）。
#
#
# system_configs:
# telegram_bot_token TG 机器人令牌。置空＝TG 通道判定不可用、
# 发送失败只落日志（cedar integrations/telegram.py
# 与 Go biz admincap/tg 同读此键、空即不可用）。
# bot_group_ids TG 正式群 id 列表（公告/播报/榜单目标群）。
# bot_update_digest_chat_id 入库播报频道 id（tg_bot/updatedigest 目标；
# 置空后其默认落点是群，而群 id 与 token
# 都已清空，无外发）。
# seekli_api_key seek.li 邮件 API 凭据（integrations/mail.py、
# Go biz mail.go 同读）。
# seekli_mailbox_id seek.li 发件邮箱 id。
# email_enabled 邮件总开关 → false（双保险）。
# email_smtp_host/user/password SMTP 兜底通道三项（provider 回落
# SMTP 时的连接与凭据）。
# webhook_alert_url 管理端告警 webhook 外呼地址。
# webhook_alert_secret 告警 webhook 签名密钥。
# remote_servers（表）:
# 全部行 is_enabled/is_active=false、url 改指内网黑洞
# （127.0.0.1:9，无监听、连接即拒）、config 清空为 '{}'
# （config 内含 MP 的 api_token、qB 的密码等凭据 JSON，一并清掉；
# 覆盖 kind=moviepilot/qbittorrent/ea/emby 全部远端）。
#
#
# payment_partner_id / payment_partner_key / payment_gateway_url
# 易支付商户三键**保留**：回调验签须与生产同一 key 才自洽
# （§4.4 明文）；易支付下单只拼 URL 返回、无服务端外呼。
# 汇率外呼（Frankfurter / open.er-api）：无凭据、无副作用，保留；
# 且**不预置**汇率缓存行——留 DV-81「过期缓存懒刷新」分支在
# 影子期自然过期验一次（§5 DV-81）。
# 站内信：只写影子库自己的表、无外发，不用管。
# ---------------------------------------------------------------------------
CLEAN_SQL=$(cat <<'SQL'
UPDATE system_configs SET value = '' WHERE key IN (
'telegram_bot_token',
'bot_group_ids',
'bot_update_digest_chat_id',
'seekli_api_key',
'seekli_mailbox_id',
'email_smtp_host',
'email_smtp_user',
'email_smtp_password',
'webhook_alert_url',
'webhook_alert_secret'
);
UPDATE system_configs SET value = 'false' WHERE key = 'email_enabled';
UPDATE remote_servers
SET is_enabled = false,
is_active = false,
url = 'http://127.0.0.1:9/shadow-blackhole',
config = '{}';
SQL
)

VERIFY_SQL=$(cat <<'SQL'
SELECT key, (value = '') AS emptied FROM system_configs
WHERE key IN ('telegram_bot_token','bot_group_ids',
'bot_update_digest_chat_id','seekli_api_key',
'seekli_mailbox_id','email_smtp_host',
'email_smtp_user','email_smtp_password',
'webhook_alert_url','webhook_alert_secret')
ORDER BY key;
SELECT key, value FROM system_configs WHERE key = 'email_enabled';
SELECT count(*) AS remote_servers_still_enabled
FROM remote_servers WHERE is_enabled OR is_active;
SELECT (value <> '') AS yipay_key_kept FROM system_configs
WHERE key = 'payment_partner_key';
SQL
)

echo "=== ledger-shadow seed (db=$PROD_DB -> $SHADOW_DB, execute=$EXECUTE) ==="

echo "--- step 0: precondition (capture must be ON in prod) ---"
echo "+ SELECT value FROM system_configs WHERE key='go_ledger_shadow'; -- on $PROD_DB, expect 'true'"
if [ "$EXECUTE" = "1" ]; then
psql_prod -t -A -c "SELECT value FROM system_configs WHERE key='go_ledger_shadow';"
fi

echo "--- step 1: record ops watermark L0 ---"
echo "+ $OPS_COUNT_CMD"
if [ "$EXECUTE" = "1" ]; then
L0=$(eval "$OPS_COUNT_CMD")
echo "L0=$L0"
mkdir -p "$(dirname "$SEED_RECORD")"
printf 'seeded_at=%s L0=%s prod_db=%s shadow_db=%s\n' \
"$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$L0" "$PROD_DB" "$SHADOW_DB" >> "$SEED_RECORD"
echo "seed record appended: $SEED_RECORD"
else
echo "(dry-run) L0 would be recorded into $SEED_RECORD"
fi

echo "--- step 2: create shadow database (if absent) ---"
# 不用 \gexec（经 docker exec 多层转义必坏）：bash 侧先查存在性再建库。
if [ "$EXECUTE" = "1" ]; then
EXISTS=$($PG_EXEC psql -U "$PGUSER" -d postgres -t -A -c \
"SELECT 1 FROM pg_database WHERE datname='$SHADOW_DB'")
if [ "$EXISTS" = "1" ]; then
echo "+ database $SHADOW_DB already exists, skip create"
else
echo "+ CREATE DATABASE $SHADOW_DB"
$PG_EXEC psql -U "$PGUSER" -d postgres -v ON_ERROR_STOP=1 -c \
"CREATE DATABASE $SHADOW_DB"
fi
else
echo "+ (dry-run) CREATE DATABASE $SHADOW_DB if absent"
fi

echo "--- step 3: snapshot prod -> shadow (pg_dump | restore) ---"
echo "+ $PG_EXEC sh -c 'pg_dump -U $PGUSER -d $PROD_DB | psql -U $PGUSER -d $SHADOW_DB -v ON_ERROR_STOP=1'"
if [ "$EXECUTE" = "1" ]; then
$PG_EXEC sh -c "pg_dump -U $PGUSER -d $PROD_DB | psql -U $PGUSER -d $SHADOW_DB -v ON_ERROR_STOP=1 -q"
fi

echo "--- step 3.5: rebuild expression index idx_item_search_grams in shadow ---"
# 根因：pg_dump 恢复时会话 search_path 为空，emby_items 的表达式索引
# idx_item_search_grams 构建时要内联解析 aetrix_item_search_vec 的
# 函数体，而函数体里以无限定名引用 aetrix_item_grams，空 search_path
# 下解析失败，ON_ERROR_STOP 使恢复中断在这条索引上——此时表与数据
# 已全部恢复，仅缺该索引。这里在影子库以 search_path=public 补建；
# IF NOT EXISTS，恢复已建成的环境下自动跳过。
FIX_INDEX_SQL="SET search_path=public; CREATE INDEX IF NOT EXISTS idx_item_search_grams ON public.emby_items USING gin (public.aetrix_item_search_vec((name)::text, (original_title)::text, (sort_name)::text, aliases, pinyin_full, pinyin_initials));"
echo "$FIX_INDEX_SQL"
if [ "$EXECUTE" = "1" ]; then
printf '%s' "$FIX_INDEX_SQL" | psql_shadow
fi

echo "--- step 4: clean outbound config in SHADOW db only ---"
echo "$CLEAN_SQL"
if [ "$EXECUTE" = "1" ]; then
printf '%s' "$CLEAN_SQL" | psql_shadow
fi

echo "--- step 5: verify cleaning (shadow db) ---"
echo "$VERIFY_SQL"
if [ "$EXECUTE" = "1" ]; then
printf '%s' "$VERIFY_SQL" | psql_shadow
fi

echo "=== done (execute=$EXECUTE) ==="
