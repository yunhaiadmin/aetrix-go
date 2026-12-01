# 起播加速：现状与缺口（relay-startup-boost 阶段 1 分析）

基线：aetrix-go main 4a615099。代码实读范围：internal/relay 全部
（relay.go / prefetch.go / hotcache.go / upstream.go / drive.go /
config.go）、cmd/relay、docs/go-migration/relay-spec.md 第 9/10 节。

生产证据（parent 2026-12-01 实测，不复测）：挂载腿上游 rcd 的
[MP:] 远程（Google Drive 团队盘）每次开流首字节约 1.7s，同文件
连发三次无预热效应（1.73/1.72/1.90s），中间偏移 2.09s；32MB 整块
6.6s（开流约 1.7s＋传输约 6.5MB/s）。起播慢＝播放器起播期连发多个
Range、每个各付一次约 1.7s 冷开；带宽本身够。

## 现状（请求路径，ServeMount）

1. tryHotCache：覆盖分段全在盘 → 本地出流；部分前缀命中（PARTIAL
   开、非后缀 Range）→ 短 206 出流；否则 miss。
2. miss → 客户端 Range 头原样透传上游，响应边泵边 tee 写穿（流
   完整覆盖的 1MiB 分段才投递；从段中间进入的首段永不投递）。
3. 跨请求预读 scheduleMountPrefetch：窗口 128MB（PREFETCH_BYTES）、
   锚点＝本次 Range 起点段、覆盖前沿起算、32MB 一块
   （PREFETCH_FETCH_BYTES）并行取（全进程信号量 4）、整块到手才
   切段投递；single-flight 同锚点去重/窗内不取消/越窗接管。
   **调度点在本次响应出流完成之后**（miss 路径在 pumpBody 之后；
   命中路径立即）。
4. 流内预读 prefetchReader 只对 Drive 腿生效（出流泵内的块队列，
   不产生额外上游请求）。
5. PlaybackInfo 预热 ScheduleMountWarmup / ScheduleDriveWarmup
   （WARMUP_BYTES 32MB、锚点 0）只有库函数，**全仓无生产调用方**
   （grep 实证：仅 prefetch.go 定义处）；独立中继服务 cmd/relay
   也没有预热入口。生产 PlaybackInfo 在 Python 进程、取流在 Go
   中继进程，两者之间没有预热通道。

## 缺口（按对起播的影响排序）

- G1 预热未接线：起播前无人预取，第一个字节请求必然冷开，且
  后续请求只能靠「第一个请求流完之后」的预读接管（见 G2）。
- G2 预读启动太晚：miss 路径要等首个响应整段流完才调度预读。
  起播期第 2..N 个 Range 在这之前到达 → 各自透传、各自冷开。
- G3 预读粒度太粗：32MB 整块到手才投递第一段。按生产速率，
  预读启动后第一段可用要等约 1.7＋32/6.5 ≈ 6.6s；起播窗内的
  Range 等不到 → 各自冷开。块内分段对请求路径不可见。
- G4 无分段级在途合并：请求路径与预读/写穿之间没有在途登记。
  某段正被取回途中，新 Range 覆盖该段时不等待、直接再开一条
  上游流（重复冷开＋重复字节）；多个并发 Range 覆盖同一段时
  同样各开各的。
- G5 首请求无大窗：首个 Range 按客户端原样透传（常见 1 字节或
  小区间探测），只带回该区间字节；播放器随后的顺序 Range 仍
  逐个冷开，直到预读接管。

## 修复设计（本 PR，只动 Go 中继）

- F1 起播大窗（治 G1/G3/G5）：identity 的上游响应头到达、meta
  登记后（planTee 时点），若段 0 未落盘且该 identity 无在途起播
  取数，立即与出流并发地发起**单条**上游请求取 [0, 起播窗)，
  流式读、每满 1MiB 整段即投递（首段在开流＋1MiB 传输后即可用，
  按生产速率约 1.85s，其后每段约 +0.15s）。窗口 env
  RELAY_HOT_CACHE_STARTUP_BYTES 默认 16MiB（钳 [0,128MiB]、
  整段对齐、0=关）。定值依据：起播期顺序读集中在文件头部；
  16MiB 按 2160p 约 10Mbps 码率约合 13 秒视频量，足够覆盖起播
  探测＋初始缓冲；整窗传输约 2.5s 落盘完毕。客户端首请求自身
  已覆盖 [0, 起播窗) 时（整文件/大区间从 0 起）跳过——其写穿流
  本身就在逐段投递头部。挂载腿与 Drive 腿共用（fetcher 与既有
  两腿取段同源）。
- F2 在途分段登记＋请求路径有界等待（治 G4）：HotCache 加分段级
  在途登记（identity → 段号集合，带完成广播）。起播取数与预读
  fetchBlock 在取数前登记覆盖段、结束（成/败）时注销并唤醒。
  请求路径 tryHotCache miss 后，若所需分段与在途登记相交 →
  有界等待段落盘（env RELAY_HOT_CACHE_STARTUP_WAIT_MS 默认
  4000ms，钳 [0,30000]），落盘后重试 tryHotCache；超时、在途
  失败或无相交 → 照旧透传（fail-open，绝不比现状差）。后缀
  Range 不等待（尾段不在起播语义内；且无登记相交时自然透传）。
- F3 预读调度提前（治 G2）：miss 路径把 scheduleMountPrefetch
  从 pumpBody 之后提前到 planTee 之后、与出流并发。single-flight
  与接管语义不变（同锚点已有窗直接返回，重复调度无副作用）。
  起播窗之外由常规 128MB 预读接续。

不动的口径：20GiB 两腿共享池上限、1MiB 分段、10GiB 磁盘余量
护栏、LRU 淘汰、写队列与代际校验、预读窗口/取数粒度/并发上限、
single-flight 接管语义、全部线形行为（状态码/响应头/错误形状）。

## 未知 / 后续（不在本 PR 硬做）

- U1 尾部索引：MKV cues、部分 MP4 moov 在文件尾部，起播期会有
  尾部 Range。本 PR 不做尾部窗口；现状行为保留（尾部 Range 透传
  冷开一次，其锚点预读随后把尾部附近窗口拉回——对 cues 本身
  过量，是否做小尾窗待生产 Range 分布观测后再定）。
- U2 播放器起播 Range 模式因客户端而异（Rex / Reflix / Infuse /
  浏览器 MSE 各不同），本 PR 按「头部顺序读＋多 Range 并发」
  通用模型设计；真实模式分布待观测打点（[range-log] 未搬，见
  relay-spec 第 15 节第 9 项）后再细调窗口定值。
- U3 Drive 腿在 ServeMount 内拿不到 drive_id/file_id/令牌，
  起播取数的 fetcher 需由 ServeDrive 经 MountArgs 注入（本 PR
  以可选函数字段承接，nil 时 Drive 腿不起播取数、行为同现状）。
