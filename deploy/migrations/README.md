# deploy/migrations

数据库结构变更的 SQL 存档。

**本目录不由任何程序自动执行。** 仓库里没有迁移运行器：真实落地靠各服务启动
阶段的幂等 ensure（例如 biz 的 `Bootstrap` 调 `countsagg.Ensure`、`useremby.go`
的 `ensureTvdbIDColumn`、worker 侧的 `browseproj` 建表），本目录的文件是它的
逐字镜像，用于审阅、审计与部署对账。不要手工对生产库执行这里的 SQL——手工跑
一次、代码侧 ensure 一次，两边口径漂移后没人能说清线上真实结构是哪一份。

## 命名

```
YYYYMMDD_<snake_case_description>.sql
```

- 日期为变更合入日期（北京时间），同日多份按语义后缀区分
  （`20261205_l063_search_func_qualify.sql`、`20261210_rebate_failures.sql`）。
- 一份文件只做一件事（一张表 / 一组列 / 一个函数族），便于按文件对账与回滚。
- 文件头必须写：变更目的、对应的代码侧 ensure 位置（文件＋函数名）、以及无法
  与 Python 现行行为对齐的差异（如有）。既有文件头即是这个格式的样例。

## 幂等

同一份 SQL 在任意次重复执行后必须得到同一结构：

| 对象 | 写法 |
|---|---|
| 表 | `CREATE TABLE IF NOT EXISTS ...` |
| 列 | `ALTER TABLE ... ADD COLUMN IF NOT EXISTS <col> <type> [NOT NULL DEFAULT ...]` |
| 索引 | `CREATE INDEX IF NOT EXISTS ...`（大表用 `CREATE INDEX CONCURRENTLY IF NOT EXISTS`，须单独一条语句、不在事务里） |
| 函数 | `CREATE OR REPLACE FUNCTION ...` |
| 触发器 | 先 `DROP TRIGGER IF EXISTS ...`，再 `CREATE TRIGGER ...` |
| 数据回填 | 只允许幂等的 upsert / `INSERT ... ON CONFLICT DO NOTHING`；禁止无条件 `INSERT` |

其它约定：

- 新增 `NOT NULL` 列必须带常量默认值（PG 11+ 为元数据操作，不重写表）。
- 加列/加索引失败只记日志、不挡进程启动的路径，须在文件头注明（既有文件即按此
  标注，例如 `20261209_announced_is_announced.sql`）。
- 表结构变更只追加：新表、新列、新索引、新函数。不改写既有列语义、不删列、不
  改列类型——线上还有上一版镜像在跑时，旧代码必须仍能读这张表。

## 执行

1. 先改代码侧的幂等 ensure（它才是权威），本地跑一遍让结构建回。
2. 把与 ensure 逐字一致的 SQL 存成新文件放进本目录。
3. 随 PR 合入；上线时由服务启动执行 ensure，不需要任何额外步骤。
4. 部署后按 `deploy/DEPLOY.md` 的验收清单核对（容器 healthy、六角色 running、
   `/api/health` 200）。

`ensure` 的失败口径逐条目定，并在文件头注明：可安全降级的（如加列、加索引）
只记日志、不挡启动；其余使启动失败，对应角色退出后由 conductor 按退避重启并
留痕，不会静默假活。排查时先看角色日志里的 DDL 报错，而不是手工补 SQL。

## 回滚

- 常规回滚以前滚为主：新增的表/列/索引对上一版代码是「不认识但可忽略」，把
  镜像 tag 退一版重发即可（`deploy/DEPLOY.md` 的小回滚）。
- 本目录不存回滚脚本。确需撤销的破坏性变更（删列、改类型、删表）单独评审，
  在变更 PR 里写清反向 SQL、停机窗口与数据迁移方案，不随常规版本发。
- 触发器/函数类变更的回滚＝把上一版定义的 `CREATE OR REPLACE` 重新执行一遍；
  上一版定义就在本目录的历史文件里，按日期取。
