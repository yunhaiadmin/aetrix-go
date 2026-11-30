# janitor 本体对拍夹具

对拍对象：Python `maintenance.janitor_tick(heavy=True)`（cedar-stack
bccc0555）vs Go `internal/workers/janitor` Runner 一轮（规格 §22）。

## 跑法

    ./rerun.sh   # 全量对拍（双边新库＋新文件树，硬比对）
    ./bench.sh   # 基准（300 会话/2000 令牌/3000 事件/3000 条目
                 # 回填/3000 扫描记录/每树 300 文件）

前置：pg-repro 容器在跑（0.0.0.0:54399）；gate-shell-repo 在
/data/home/gate-shell-repo；smoke-venv 有 cedar 依赖。

## 种子覆盖（parity 模式）

- 会话：stale 未结算 / stale 已结算 / 新鲜 / NULL 心跳 / 保留期
  内外各一（SESSION_RETENTION_DAYS=30 行使裁剪分支）。
- 令牌：过期 / 未过期 / 无过期时间。
- facets：水位下条目（不动）/ 水位上重建（含去重、strip、旧值
  替换）/ 孤儿行（FK 用 session_replication_role 技巧种入）/
  软删条目（两边都跳过——Python 靠 ORM 全局软删钩子）。
- last_content：series 取未软删单集最大值、软删集不计、普通行
  取自身 date_added、软删行跳过。
- 扫描：目录状态孤儿、扫描记录孤儿＋每库超 keep（20）裁剪、
  一条 running 记录使 idle_gc 两边同为 false（确定性）。
- 保留期：三类事件表各自界内外；drive 错误事件用 config 覆盖
  10 天（非默认 14）。
- ai_usage：90 天界内外（固定日期串）。
- 文件树（双边各自独立目录、同名同大小同 mtime）：字幕过期＋
  超量淘汰；TMDB 过期 json＋超 cap（1MiB）淘汰＋临时文件清理；
  图片引用原图/配置档位缩略图（protected）/非档位变体/级联删
  孤儿对/孤儿缩略图/保护期内新文件/快照安全界未来文件/pass1
  淘汰，期望 images_pruned=5、freed=180000。

## 归一化（仅一处）

会话行里由运行时刻写下的时间戳（NULL 心跳行的 ended_at、
未结算行的 rewards_settled_at）在 dump 里记为 "SET" 只断言
非空；其余字段（含 ended_at=last_update_at 的逐字值、已结算
标记的原值）全部逐字硬比。rounds 字典 19 键逐键全等，
compare 不放宽。
