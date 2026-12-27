package biz

import (
	"fmt"
	"strconv"
	"strings"
)

// 充值手续费模型（2026-12-27 分渠道 + 小数费率）：
//
//   - 配置值一律是「百分比小数文本」（如 "5"、"5.5"、"5.75"，最多两位
//     小数，0~100），写面由 bizcfg 的 DecimalPlacesSpec 校验归一化；
//     计算时统一转成整数基点 bp（1% = 100bp），全程不做浮点运算。
//   - wallet_topup_fee_pct 保留为全局默认（兜底）；渠道专属键
//     wallet_topup_fee_pct_alipay / _wxpay / _qqpay 显式配置时覆盖全局，
//     未配置（空/缺行）或存了非法值时回退全局默认——非法值记日志告警，
//     绝不静默变成 0%。
//   - 数字货币（USDT/TON 等 epusdt 通道）恒为 0 免手续费，不走配置。
//   - 金额运算统一走 big.Rat 有理数 + ROUND_HALF_UP 取整到分，与旧
//     computeTopup 的整数百分比结果逐分一致。

// topupFeeChannelKeys 是渠道专属手续费配置键与支付方式的映射
// （顺序即管理端展示序；与法币支付方式白名单 alipay/wxpay/qqpay 对齐）。
var topupFeeChannelKeys = []struct{ Method, Key string }{
	{"alipay", "wallet_topup_fee_pct_alipay"},
	{"wxpay", "wallet_topup_fee_pct_wxpay"},
	{"qqpay", "wallet_topup_fee_pct_qqpay"},
}

// topupFeeMaxBp 是手续费上限 100%（10000 基点）。
const topupFeeMaxBp int64 = 10000

// parseFeePctBp 把百分比文本严格解析为基点（1bp = 0.01%）。
// 合法形态：非负十进制数，最多两位小数，取值 0~100；不接受正负号、
// 指数、千分位等任何其它写法。非法返回 ok=false（调用方决定回退/报错）。
func parseFeePctBp(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	whole := s
	frac := ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		whole, frac = s[:i], s[i+1:]
		if len(frac) < 1 || len(frac) > 2 {
			return 0, false
		}
	}
	if whole == "" || len(whole) > 3 {
		return 0, false
	}
	for _, c := range whole {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	for _, c := range frac {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, false
	}
	var f int64
	if frac != "" {
		for len(frac) < 2 {
			frac += "0"
		}
		f, err = strconv.ParseInt(frac, 10, 64)
		if err != nil {
			return 0, false
		}
	}
	bp := w*100 + f
	if bp < 0 || bp > topupFeeMaxBp {
		return 0, false
	}
	return bp, true
}

// formatFeeBpPct 把基点渲染成百分比文本：500→"5"、550→"5.5"、
// 575→"5.75"、1→"0.01"（整数拆分，无浮点尾零/毛刺）。
func formatFeeBpPct(bp int64) string {
	if bp < 0 {
		bp = 0
	}
	whole := bp / 100
	frac := bp % 100
	switch {
	case frac == 0:
		return strconv.FormatInt(whole, 10)
	case frac%10 == 0:
		return fmt.Sprintf("%d.%d", whole, frac/10)
	default:
		return fmt.Sprintf("%d.%02d", whole, frac)
	}
}

// feeBpJSON 把基点转成 JSON 数字字面量：5.5 输出 5.5，不是
// 5.500000000001 这类浮点毛刺；整数百分比仍输出整数（3 而非 3.0），
// 对旧前端/旧调用方保持完全一致。
func feeBpJSON(bp int64) PyNum {
	return PyNum{Raw: formatFeeBpPct(bp)}
}

// legacyFeePctSnapshot 把基点折算成旧整数列 fee_pct_snapshot 的近似值
// （四舍五入到整数百分比）：整数费率（500→5）精确不变，小费率（550→6）
// 只作旧读方的兼容近似，权威值在新列 fee_bp_snapshot。
func legacyFeePctSnapshot(bp int64) int64 {
	if bp <= 0 {
		return 0
	}
	return (bp + 50) / 100
}

// topupFeeBpFor 返回某支付方式本次充值适用的手续费基点（已含渠道回退）：
// 数字货币恒 0（免手续费）；法币优先取渠道专属配置，未配置时回退全局
// 默认 wallet_topup_fee_pct。
func (c walletCfg) topupFeeBpFor(method string, isCrypto bool) int64 {
	if isCrypto {
		return 0
	}
	if bp, ok := c.TopupFeeBpByMethod[method]; ok {
		return bp
	}
	return c.TopupFeeBp
}
