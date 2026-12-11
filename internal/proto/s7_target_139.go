package proto

// S7 · yun139 挂载提供者（mount_yun139.Yun139Mount）：
// sidecar 形态（ProviderRuntimeClient 经 unix socket 与 139
// sidecar 进程握手换链）。确定性部分逐字移植：总开关
// YUN139_ENABLED 默认关、关时构造即 MountError。开关开后的
// sidecar 运行时协议未移植——触发即响亮报错，登记规格 §18。

import (
	"context"
	"os"
)

// yun139Enabled 对齐 yun139_enabled（env 每次现读）。
func yun139Enabled() bool {
	v, ok := os.LookupEnv("YUN139_ENABLED")
	if !ok {
		v = "0"
	}
	return v != "0" && v != "false" && v != "False" && v != ""
}

func (p *yun139Provider) resolveFinal(ctx context.Context, rel string) (playTarget, error) {
	if !yun139Enabled() {
		return playTarget{}, &mountError{Msg: "139 挂载未启用（YUN139_ENABLED=1 开启；默认关，关时不许静默当成空库）"}
	}
	// 开关开 → Python 经 sidecar 运行时换链；该协议未移植（§18 DV）。
	return playTarget{}, &mountError{Msg: "139 sidecar 换链未移植（见规格 §18 偏差登记）"}
}
