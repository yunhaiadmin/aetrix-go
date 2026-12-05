# 部署：全合一镜像（构建一次、全滚）

2026-12-05 起，自建服务只有一个镜像 **aetrix-app**
（`deploy/Dockerfile.app`）：五个 Go 二进制＋双前端静态＋nginx
全在里面，六个容器（web/biz/readapi/proto/worker/relay）仍按
原角色分开跑、共用同一 tag，角色由容器 command 第一个参数选
（`deploy/entrypoint.sh` 分发）。postgres/redis/tls-bridge 不是
自建镜像，不在此列。原五个 `deploy/Dockerfile.<svc>` 与
`Dockerfile.frontend` 已删除。

## 一版的完整流程

以下在生产机执行（检出目录 /opt/aetrix-go-src，compose 文件在
/opt/aetrix-backend-stage/portal，项目名 aetrix-portal）：

1. **定版**：六份 compose（deploy/docker-compose.go-*.yml 五份
   ＋ deploy/docker-compose.frontend.yml）的 `image:` tag 同步
   改为新版号 `aetrix-app:step<N>`（N 每发一版递增），随代码
   PR 一起合入；portal 侧副本同步换成新版文件。
2. **构建一次**：在目标 commit 的检出根目录：
   `docker build -f deploy/Dockerfile.app -t aetrix-app:step<N> .`
3. **全滚**：六个服务逐个用各自 compose 重建（--no-build，
   一律带 `-p aetrix-portal`；web 另带 frontend override）：
   `docker compose -p aetrix-portal -f docker-compose.go-<svc>.yml up -d --no-build`
   web：`docker compose -p aetrix-portal -f docker-compose.frontend.yml -f docker-compose.frontend.override.yml up -d --no-build --force-recreate aetrix-web`
4. **验收**（三项齐才算生效）：逐容器 `docker inspect` 镜像 ID
   已变为新镜像；各 Go 服务内网 /api/health 与 web 本地
   /api/health 200；**公网** https://cdn.aetrix.love/api/health
   200（只验本地不算完——web 的 nginx 上游在后端容器换 IP 时
   靠动态解析自愈，公网口径是唯一全链证据）。
5. **回滚**：六份 compose 的 tag 改回上一版 step 号、重复第 3
   步。上一版镜像至少保留一版再清（清镜像缓存时注意别删在用
   与上一版）。

## 注意

- 六个服务必须同 tag 全滚，不要只滚其中几个：全合一的意义
  就是版本永不参差（旧形态下 biz step9 与 proto step7 并存
  这类情况不再出现）。
- env_file、volumes、healthcheck、GOMEMLIMIT 等都在各自
  compose 与 .env.go-<svc> 里，本次合并一概未动；改镜像不要
  顺手改它们。
- proto/relay 的热缓存目录在 aetrix_data 卷上（/data/
  relay-hot-cache-proto、/data/relay-hot-cache-go），路径一字
  未变，换镜像不丢缓存。
