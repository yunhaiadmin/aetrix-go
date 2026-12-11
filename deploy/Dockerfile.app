# syntax=docker/dockerfile:1
# aetrix-app 全合一镜像（2026-12-05 用户点选「全合：Go 服务＋前端一个镜像」；
# 2026-12-07 再进一步：六个角色合进一个容器，用户对标自建项目形态拍板）。
#
# 五个 Go 服务二进制＋双前端静态＋nginx 装进一个镜像；2026-12-07 起
# 六个角色在同一个容器里跑：容器入口是看护进程 cmd/conductor
# （PID 1，拉起 nginx＋五个 Go 二进制、单角色崩溃只重启该角色、
# 聚合健康检查），编排见 deploy/docker-compose.app.yml。单角色直跑
# 仍可经 deploy/entrypoint.sh（--entrypoint 覆盖或 conductor 的
# 角色名子命令）。原 deploy/Dockerfile.<svc> 五个与
# Dockerfile.frontend 已删除，各自的构建/运行口径全部并入本文件——
# 改任一服务的构建参数或运行依赖，先看这里的逐项注释，不要另起镜像。
#
# ---- Go 构建阶段（口径与原单服务 Dockerfile 逐项一致）----
# 五个二进制同一阶段编出：biz/readapi/proto/relay 用
# CGO_ENABLED=0 go build -trimpath（静态、无 cgo、可移植）；
# worker/readapi/proto 额外 -tags nodynamic（WebP 编码器钉死纯 Go
# 后端，规格 §8，避免部署机恰好装有不同版本系统 libwebp 时行为漂移；
# readapi/proto 自批 16 nativewebp 并入 gen2brain 后同样链入编码器）。
FROM golang:1.27-alpine AS go-build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/aetrix-biz ./cmd/biz \
 && CGO_ENABLED=0 go build -trimpath -tags nodynamic -o /out/aetrix-readapi ./cmd/readapi \
 && CGO_ENABLED=0 go build -trimpath -tags nodynamic -o /out/aetrix-proto ./cmd/proto \
 && CGO_ENABLED=0 go build -trimpath -tags nodynamic -o /out/aetrix-worker ./cmd/worker \
 && CGO_ENABLED=0 go build -trimpath -o /out/aetrix-relay ./cmd/relay \
 && CGO_ENABLED=0 go build -trimpath -o /out/aetrix-conductor ./cmd/conductor

# ---- 前端构建阶段（与原 Dockerfile.frontend 逐字一致）----
# 用 node:22-slim（glibc）而不是 alpine（musl）：实测在 alpine 上
# 构建 admin_frontend 会直接失败（vite 解析 index.html 阶段报
# modulepreload-polyfill 必须 external），而同一 lockfile 在 CI
# （ubuntu + node 22）是通过的——构建环境与 CI 对齐，行为可预期。
# 只改构建阶段；vite 产物是纯静态文件，不受 libc 影响。
FROM node:22-slim AS user-build
WORKDIR /src/user_frontend
COPY user_frontend/package*.json ./
RUN npm ci --no-audit --no-fund
COPY user_frontend/ ./
RUN npm run build-only

FROM node:22-slim AS admin-build
WORKDIR /src/admin_frontend
COPY admin_frontend/package*.json ./
RUN npm ci --no-audit --no-fund
COPY admin_frontend/ ./
RUN npm run build

# ---- 运行阶段 ----
# 基础与原 web 镜像同系（nginx:1.30.7-alpine）：web 角色经分发
# 入口走官方 /docker-entrypoint.sh，启动路径与原前端镜像逐字
# 一致。运行依赖取五个服务的并集：
#   ca-certificates —— 五个服务全部 https 上游校验要用（TG/通知、
#     图片代理、协议面回源与 TMDB、Drive 腿）
#   ffmpeg（含 ffprobe）—— proto 的 G6 stream 封字幕抽取走
#     ffmpeg 子进程（缺了恒 503）；worker 的 episode_still 截帧
#     与 probe 的 ffprobe 兜底同样调子进程（缺了静默失败、耗
#     尝试次数）——原 proto/worker Dockerfile 的事故注释，不要
#     为了省体积拆掉
#   mediainfo —— worker probe 的 MediaInfo 兜底子进程
FROM nginx:1.30.7-alpine
RUN apk add --no-cache ca-certificates ffmpeg mediainfo
COPY --from=go-build /out/aetrix-biz /usr/local/bin/aetrix-biz
COPY --from=go-build /out/aetrix-readapi /usr/local/bin/aetrix-readapi
COPY --from=go-build /out/aetrix-proto /usr/local/bin/aetrix-proto
COPY --from=go-build /out/aetrix-worker /usr/local/bin/aetrix-worker
COPY --from=go-build /out/aetrix-relay /usr/local/bin/aetrix-relay
COPY --from=go-build /out/aetrix-conductor /usr/local/bin/aetrix-conductor
# 封面渲染字体（assets/fonts，NotoSansSC 子集，OFL 1.1）：封面渲染器
# 的默认查找路径第一位是 /usr/local/share/aetrix/fonts——生产该路径
# 有宿主机 bind-mount（阶段目录 assets/fonts），2026-12-03 阶段目录
# 重建把字体弄丢、三天无字封面无人察觉。镜像里备两份：一份在默认
# 路径（无挂载的容器直接可用），一份在二进制同目录的 assets/fonts
# （渲染器查找路径第三位；挂载目录为空时兜底命中，不被空挂载遮住）。
COPY --from=go-build /src/assets/fonts /usr/local/share/aetrix/fonts
COPY --from=go-build /src/assets/fonts /usr/local/bin/assets/fonts
COPY --from=user-build /src/user_frontend/dist /usr/share/nginx/html/
COPY --from=admin-build /src/admin_frontend/dist /usr/share/nginx/html/admin/
# nginx.conf 是模板：${BACKEND_HOST} 由启动钩子渲染（见 docker/web-entrypoint.sh）。
COPY docker/nginx.conf /etc/nginx/conf.d/default.conf.template
COPY docker/web-entrypoint.sh /docker-entrypoint.d/15-backend-host.sh
RUN chmod +x /docker-entrypoint.d/15-backend-host.sh
COPY deploy/entrypoint.sh /usr/local/bin/aetrix-entrypoint
RUN chmod +x /usr/local/bin/aetrix-entrypoint
# relay 热缓存目录（原 Dockerfile.relay 同款）：生产以 aetrix_data
# 卷覆盖 /data，本行只保证镜像单独跑时目录也在。
RUN mkdir -p /data/relay-hot-cache-go
EXPOSE 80 18081 18082 18083 18084
# 容器入口＝看护进程（无参数＝看护六角色；health/status/角色名
# 子命令见 cmd/conductor）。aetrix-entrypoint 保留在镜像里，
# --entrypoint 覆盖时仍可按旧口径单角色直跑。
ENTRYPOINT ["/usr/local/bin/aetrix-conductor"]
# 镜像级健康检查＝看护的聚合健康（六角色存活＋五个 HTTP 健康
# 端点现场探测），与 compose 里的 healthcheck 同口径。
HEALTHCHECK --interval=30s --timeout=10s --start-period=40s --retries=3 \
  CMD ["/usr/local/bin/aetrix-conductor", "health"]
