#!/bin/sh
# aetrix-app 全合一镜像的角色分发入口（deploy/Dockerfile.app）。
#
# 背景：2026-12-05 起五个 Go 服务镜像与前端 web 镜像合为一个
# aetrix-app 镜像；2026-12-07 起六个角色合进一个容器、默认入口
# 改为看护进程 cmd/conductor。本脚本保留为单角色直跑的兼容/调试
# 路径（docker run --entrypoint aetrix-entrypoint 或旧六容器编排
# 配合旧 tag 时用），角色由第一个参数选：
#   web     → 走 nginx 官方入口 /docker-entrypoint.sh，与原
#             Dockerfile.frontend 镜像的启动路径逐字一致（含
#             /docker-entrypoint.d/15-backend-host.sh 渲染钩子）
#   biz / readapi / proto / worker / relay
#           → exec 对应 Go 二进制，其余参数原样透传
# 全部用 exec 交接：PID 1 与信号语义和原单服务镜像（ENTRYPOINT
# 直指二进制）一致，worker 的 kill -0 1 健康检查口径不变。
# 无参数时默认 web（与原前端镜像的默认 CMD 一致）。
set -e

role="${1:-web}"
if [ "$#" -gt 0 ]; then
    shift
fi

case "$role" in
    web)
        exec /docker-entrypoint.sh nginx -g 'daemon off;'
        ;;
    biz|readapi|proto|worker|relay)
        exec "/usr/local/bin/aetrix-$role" "$@"
        ;;
    *)
        echo "aetrix-entrypoint: unknown role '$role' (want web|biz|readapi|proto|worker|relay)" >&2
        exit 64
        ;;
esac
