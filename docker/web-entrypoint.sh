#!/bin/sh
# 前端 nginx 容器启动钩子：把 nginx.conf 模板拷成最终配置。
# 模板已无占位变量（旧 Python 后端死上游与占位渲染管线已删，
# L-064），原样拷贝即可，nginx 自带的 $host/$uri/$remote_addr
# 等字段不受影响。
set -e

cp /etc/nginx/conf.d/default.conf.template /etc/nginx/conf.d/default.conf
