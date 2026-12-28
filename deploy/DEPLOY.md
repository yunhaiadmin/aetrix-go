# 部署：全合一镜像＋单容器（构建一次、一容器全滚）

2026-12-05 起自建服务只有一个镜像 **aetrix-app**
（`deploy/Dockerfile.app`）：五个 Go 二进制＋双前端静态＋nginx
全在里面。2026-12-07 起六个角色（web/biz/readapi/proto/
worker/relay）合进**一个容器**跑：容器入口是看护进程
`cmd/conductor`（PID 1），它拉起 nginx＋五个 Go 二进制、单
角色崩溃只重启该角色（退避 1s→30s，不连带整容器）、SIGTERM
转发＋孤儿回收、六角色状态落 /run/aetrix/status.json 并提供
聚合健康检查。服务代码零改动，合并只动镜像入口、nginx 上游
（三个 Go 上游改 127.0.0.1 回环，见 docker/nginx.conf 内注释）
与编排。postgres/redis/tls-bridge 不是自建镜像，不在此列。
单容器合并前的六服务编排留档在 `deploy/archive/`（回滚用）。

## 一版的完整流程

以下在生产机执行（检出目录 /opt/aetrix-go-src，compose 文件在
/opt/aetrix-backend-stage/portal，项目名 aetrix-portal）：

0. **首次切换前置**（仅从六容器形态切过来这一次）：生产侧
   `docker-compose.frontend.override.yml` 里发布 80:80 的服务
   键须从 `aetrix-web` 改名为 `aetrix-app`（发布面逐项不变）；
   portal 目录放新版 `docker-compose.app.yml`。切换上线并验收
   后，旧六个容器用各自旧 compose `down` 摘除（顺序：先起新
   单容器验通，再摘旧的；摘除前确认没有流量还打在旧 web 上）。
1. **定版**：`deploy/docker-compose.app.yml` 的 `image:` tag
   改为新版号 `aetrix-app:step<N>`（N 每发一版递增），随代码
   PR 一起合入；portal 侧副本同步换成新版文件。
2. **构建一次**：在目标 commit 的检出根目录：
   `docker build -f deploy/Dockerfile.app -t aetrix-app:step<N> .`
   候选先行（首次切换或大改时）：先打 `aetrix-app:candidate`
   在生产机以独立容器名/独立网络试拉，验「六进程都在＋聚合
   健康 healthy＋/api/health 200」再转正发版。候选网络必须与
   生产网络（aetrix-portal_default）隔离、新建空网络，解析不
   到任何旧容器名——2026-12-09 step35 候选跑在生产网上，
   health 200 实际是旧 biz 回的、容器内代理路径从未被验到，
   切版后全 502（假通过）。只看端口 200 不算验到：须证明
   health 是候选自己的进程回的（看候选容器内 biz 日志、或停
   候选内 biz 后 health 应变 502、再恢复）。
3. **发版**：单服务重建：
   `docker compose -p aetrix-portal -f docker-compose.app.yml -f docker-compose.frontend.override.yml up -d --no-build`
4. **验收**（齐才算生效）：`docker inspect` 镜像 ID 已变为新
   镜像；容器 health 为 healthy（聚合健康）；`docker exec
   aetrix-app aetrix-conductor status` 六角色均为 running；
   本地经 web 的 /api/health 200；**公网**
   https://cdn.aetrix.love/api/health 200（只验本地不算完）。
   角色级抽查：`docker exec aetrix-app aetrix-conductor health`
   退出码 0；日志 `docker logs aetrix-app` 带 [role] 前缀六角色
   俱全。
5. **回滚**：
   - 小回滚（单容器形态内）：compose 的 tag 改回上一版 step
     号、重复第 3 步。上一版镜像至少保留一版再清。
   - 大回滚（回六容器形态）：用 `deploy/archive/` 的六份
     compose＋**合并前的镜像 tag**（新镜像的 nginx 上游是回环
     地址，配旧编排必 502，不许混搭），逐个 up -d；portal 侧
     override 的服务键改回 `aetrix-web`。

## 注意

- 六个角色必须同版：单容器形态下版本参差在结构上不可能发生
  （一个镜像一个容器），这正是合并的目的之一。
- env_file、volumes 与各角色的 env 口径都在
  `deploy/docker-compose.app.yml` 文件头有与旧六容器的逐项
  对照表；改编排先对那张表，不要凭记忆拼。多读者须分值的键
  （EMBY_IMAGE_DIR、RELAY_HOT_CACHE_DIR、ENRICH_WORKER）在
  conductor 的角色表里（cmd/conductor/main.go 的 roleSpecs，
  有测试钉住），不在 compose 的 environment 里找。
- proto/relay 的热缓存目录在 aetrix_data 卷上（/data/
  relay-hot-cache-proto、/data/relay-hot-cache-go），路径一字
  未变，换镜像/换编排不丢缓存。
- 仓库外提醒：parent 侧的 `~/workspace/bin/deploy-frontend.sh`
  （不在本仓）仍按六容器全滚编写（六份 compose 改 tag、六个
  up -d、逐容器 inspect 验收）。切换单容器后该脚本须同步改
  为单 compose/单服务口径，否则自动发版链会滚错对象——此项
  不在本仓 PR 范围，发版前由 parent 先行处理。

## tls-bridge 日志卫生（L-087/L-033，宿主机一次性执行）

tls-bridge 不在 compose 编排内、配置在宿主机
`/opt/aetrix-tls/nginx.conf`，发版不会自动带上。以下步骤由
parent 在生产机执行一次（不在代码 PR 内自动生效），做完在
台账 L-087 记结案：

1. **脱敏**：备份 `nginx.conf` 后，把
   `deploy/tls-bridge/access-log-redact.conf` 拷到
   `/opt/aetrix-tls/`，在 `nginx.conf` 的 `http {}` 内加
   `include /opt/aetrix-tls/access-log-redact.conf;`（路径按
   容器内挂载点调整），并把现有 `access_log` 行的格式名
   （`main`/`combined` 或缺省）改成 `aetrix_timed`，日志路径
   不变。`docker exec aetrix-tls-bridge nginx -t` 通过后
   `docker exec aetrix-tls-bridge nginx -s reload`。
2. **验脱敏**：等几条真实请求后只计数不取值核对——
   `docker logs aetrix-tls-bridge --since 5m | grep -c 'sign=\*\*\*'`
   应大于 0（有签名请求时），且同窗口
   `grep -E 'sign=[^&*]'` 明文计数为 0；api_key、danmu 同法。
3. **日志轮转**：docker 的 log-opt 不能改现存容器，须重建。
   先 `docker inspect aetrix-tls-bridge` 存下镜像、挂载、端口、
   网络、restart 策略与命令，按原参数重建并加
   `--log-opt max-size=10m --log-opt max-file=5`
   （与 app compose 的 logging 口径一致）；epusdt 容器同法
   核一遍 LogConfig，缺轮转一并重建。重建窗口内公网短暂
   不可达，挑低峰并预先告知。**不要**直接 truncate 正在写
   的 json.log（docker 持 fd，copytruncate 可能丢行/写坏）。
4. **旧日志处置**：旧 json.log（已 142M）含历史明文
   sign/api_key/弹幕 token。容器重建删除后其日志随之消失；
   若另有备份拷贝，一并删除。弹幕 token 有效期 365 天，
   建议站长在站内重新生成弹幕地址轮换一次；播放签名按条目
   时长过期、api_key 令牌轮换与否由站长定。
5. **收尾核对**：`docker inspect` 新容器 LogConfig 含
   max-size/max-file；公网 `https://cdn.aetrix.love/api/health`
   200；新日志脱敏计数同第 2 步复核一次。
