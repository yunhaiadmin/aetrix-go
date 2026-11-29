# aetrix-go

Aetrix 后端分步迁移 Go 的独立仓库（私有）。

- 主项目（现行 Python 后端与前端）：`yunhaiadmin/cedar-stack`
- 迁移方式：按风险从低到高逐块搬，每步独立上线、可单独回滚；前端与数据库表结构全程不动。
- 定格任务清单与进度在 cedar-stack 侧的目标档案中维护；本仓 `docs/go-migration/` 存放盘点与迁移文档。

当前进度：第 0 步「盘点与地基」（见本仓首个 PR）。
