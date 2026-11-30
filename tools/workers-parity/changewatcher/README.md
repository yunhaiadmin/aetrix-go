# changewatcher 对拍夹具

第 4 步 S3-A5（规格 scan-scrape-spec S3）：change_watcher 追新
轮询的 Python/Go 对拍——同种子（三来源：本地目录/假 RC/假
Drive）+ 同目录树，两边各跑两轮 _check_once，入队捕获与
chase 三表终态逐项全等才算过。

## 复跑

```sh
sh tools/workers-parity/changewatcher/rerun.sh
```

前置：pg-repro 容器在跑（0.0.0.0:54399），cedar-stack 克隆在
`/data/home/gate-shell-repo`（CEDAR_REF 可覆盖），
`/data/home/smoke-venv` 有 cedar 依赖。假 Drive（18765）/
假 RC（18766）/假 Redis（18767）只在对拍期间跑，跑完即停。

## 构成

- gen_sa.py — 合成 SA JSON（测试密钥，非真实凭据）。
- fake_drive.py — 假 Drive API：POST /token + files 列举
  （按 parent），树文件每次现读。
- fake_rc.py — 假 rclone RC：operations/list +
  config/listremotes，树文件每次现读。
- seed.py — cedar ORM 建表并写种子（场景见文件头注释），
  同时产出一轮态的两棵树与 rclone.conf。
- run_python.py — 真 _check_once 两轮：FILES_URL/TOKEN_URL
  指向假端点、enqueue_targeted 打桩捕获；轮间 mutate.py 变异。
- godriver/ — Go 侧驱动：真 driveauth 池 + 真 changewatcher
  .Runner（DriveAPIBase 指假端点），轮间等价变异；两轮之间
  rerun.sh 把树与本地文件恢复成一轮态，保证变异幂等。
- dump.py / compare.py — 终态导出与比对（判据见 compare.py
  头；mod_ts 等时刻量不比）。

## 比对口径

硬判全等：两轮 captures 集合、chase_file_snapshot /
chase_source_state / chase_run 终态、chase_new_last_found。
_drive_changes_active 两侧都为假（夹具不跑 drive_changes）。
Pan115 提供者未移植（登记偏差 D-S3-3），本夹具不覆盖。
