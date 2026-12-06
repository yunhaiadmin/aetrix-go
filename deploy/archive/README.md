# 留档：单容器合并前的六服务 compose（回滚专用）

2026-12-07 单容器合并（六角色一容器，入口看护 cmd/conductor）
之前的六份 compose 原样留档于此，**只供回滚，不要用于新部署**：

- docker-compose.frontend.yml（web 角色）
- docker-compose.go-biz.yml / go-readapi / go-proto / go-relay / go-worker

回滚到六容器形态的条件与步骤见 deploy/DEPLOY.md「回滚」节：
这六份文件必须与**合并前的镜像 tag**（如 aetrix-app:step12）
配对使用，不要拿合并后的新镜像跑旧编排——新镜像里 nginx 的
三个 Go 上游已改成 127.0.0.1（同容器回环），六容器形态下 web
容器里没有 Go 进程，/api/、/emby/ 会全量 502。回滚时把六份
文件的 image: 改回目标旧 tag、复制回 portal 目录逐个 up -d
即可。
