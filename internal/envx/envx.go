// Package envx 是全仓唯一的 env/config 数值解析助手（工程攻坚批 13a：
// 原 57 个逐包复刻的 envInt/envFloat/... 合一）。
//
// 语义变体是历史事实、不是疏忽，合一时逐项保留、不得擅自归一：
//   - 「夹缺省」版（*ClampDef）：缺失/非法回缺省后仍按 lo/hi 夹取，
//     hi<=0 表示无上限（worker 群与 tmdb 的口径）；
//   - 「不夹缺省」版（无后缀）：缺失/非法直接回缺省原文，夹取只作用
//     于成功解析的值（biz/proto/readapi/relay/scan 的口径）；
//   - 特殊回落（FloatFallback/Loose/Py/Positive/Strict）各有调用方
//     依赖的既有行为，逐字保留。
//
// 入参一律是已取出的原始字符串：cfg.Get(key, "")、os.Getenv(key) 或
// getenv(key) 由调用方决定来源，本包不碰配置通道。
package envx

import (
	"os"
	"strconv"
	"strings"
)

// Int 解析整数并夹到 [lo, hi]；缺失/非法回缺省（不夹缺省）。
func Int(raw string, def, lo, hi int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// IntClampDef 解析整数并夹到 [lo, hi]；缺失/非法回缺省，且缺省
// 本身也参与夹取；hi<=0 表示无上限。
func IntClampDef(raw string, def, lo, hi int) int {
	v := def
	if raw = strings.TrimSpace(raw); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			v = n
		}
	}
	if v < lo {
		v = lo
	}
	if hi > 0 && v > hi {
		v = hi
	}
	return v
}

// IntMinClampDef 解析整数并夹下限；缺省本身也参与夹取。
func IntMinClampDef(raw string, def, min int) int {
	v := def
	if raw = strings.TrimSpace(raw); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			v = n
		}
	}
	if v < min {
		v = min
	}
	return v
}

// IntPlain 解析整数；缺失/非法回缺省，不夹取。
func IntPlain(raw string, def int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return v
}

// IntPlainGetenv 同 IntPlain，来源是 getenv 函数；getenv 为 nil
// 时回缺省（dynamiclibrary/mergeversions 的既有口径）。
func IntPlainGetenv(getenv func(string) string, key string, def int) int {
	if getenv == nil {
		return def
	}
	return IntPlain(getenv(key), def)
}

// IntStrictGetenv 同 IntPlainGetenv，但解析走严格十进制扫描
// （dynamiclibrary parseIntStrict 原样搬入：只认可选符号+数字，
// 溢出按 int 回绕——与 Atoi 溢出报错的差异是既有行为，保留）。
func IntStrictGetenv(getenv func(string) string, key string, def int) int {
	if getenv == nil {
		return def
	}
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def
	}
	n, err := parseIntStrict(v)
	if err != nil {
		return def
	}
	return n
}

var errParse = strconv.ErrSyntax

func parseIntStrict(s string) (int, error) {
	var n int
	var neg bool
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		neg = s[i] == '-'
		i++
	}
	if i >= len(s) {
		return 0, errParse
	}
	for ; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, errParse
		}
		n = n*10 + int(s[i]-'0')
	}
	if neg {
		n = -n
	}
	return n, nil
}

// IntPy 是 biz usermedialib 的 Python 口径：lo 与 hi 同为 0 时
// 不夹取，否则双边夹（缺失/非法回缺省、不夹缺省）。
func IntPy(raw string, def, lo, hi int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if lo != 0 || hi != 0 {
		if n < lo {
			n = lo
		}
		if n > hi {
			n = hi
		}
	}
	return n
}

// IntLoose 是 readapi 的宽松口径：直解析失败后去掉下划线再试
// （Python int("1_000") 兼容），仍失败回缺省。
func IntLoose(raw string, def int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	if v, err := strconv.Atoi(raw); err == nil {
		return v
	}
	if v, err := strconv.Atoi(strings.ReplaceAll(raw, "_", "")); err == nil {
		return v
	}
	return def
}

// IntPositive 是 cmd 入口的口径：只接受正整数，其余回缺省。
func IntPositive(raw string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && v > 0 {
		return v
	}
	return def
}

// Int64 解析 int64 并夹到 [lo, hi]；缺失/非法回缺省（不夹缺省）。
func Int64(raw string, def, lo, hi int64) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return def
	}
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// Int64Min 解析 int64 并夹下限；缺失/非法回缺省（不夹缺省）。
func Int64Min(raw string, def, min int64) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return def
	}
	if v < min {
		return min
	}
	return v
}

// Int64MinClampDef 解析 int64 并夹下限；缺省本身也参与夹取。
func Int64MinClampDef(raw string, def, lo int64) int64 {
	v := def
	if raw = strings.TrimSpace(raw); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
			v = n
		}
	}
	if v < lo {
		v = lo
	}
	return v
}

// Int64Plain 解析 int64；缺失/非法回缺省，不夹取。
func Int64Plain(raw string, def int64) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return def
	}
	return v
}

// Int64FloatFallback 是 biz adminalerts 的口径：整数解析失败时
// 再按浮点解析并截断（"1.9" → 1），仍失败回缺省。
func Int64FloatFallback(raw string, def int64) int64 {
	if raw == "" {
		return def
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		if f, ferr := strconv.ParseFloat(strings.TrimSpace(raw), 64); ferr == nil {
			return int64(f)
		}
		return def
	}
	return n
}

// Float 解析浮点；缺失/非法回缺省，不夹取。
func Float(raw string, def float64) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return def
	}
	return v
}

// FloatMin 解析浮点并夹下限；缺失/非法回缺省（不夹缺省）。
func FloatMin(raw string, def, min float64) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return def
	}
	if v < min {
		return min
	}
	return v
}

// FloatRange 解析浮点并夹到 [lo, hi]；缺失/非法回缺省（不夹缺省）。
func FloatRange(raw string, def, lo, hi float64) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return def
	}
	if v < lo {
		v = lo
	}
	if v > hi {
		v = hi
	}
	return v
}

// FloatMinClampDef 解析浮点并夹下限；缺省本身也参与夹取。
func FloatMinClampDef(raw string, def, min float64) float64 {
	v := def
	if raw = strings.TrimSpace(raw); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			v = f
		}
	}
	if v < min {
		v = min
	}
	return v
}

// FloatRangeClampDef 解析浮点并夹到 [lo, hi]；缺省本身也参与
// 夹取；hi<=0 表示无上限。
func FloatRangeClampDef(raw string, def, lo, hi float64) float64 {
	v := def
	if raw = strings.TrimSpace(raw); raw != "" {
		if f, err := strconv.ParseFloat(raw, 64); err == nil {
			v = f
		}
	}
	if v < lo {
		v = lo
	}
	if hi > 0 && v > hi {
		v = hi
	}
	return v
}

// Str 取字符串：去空白后非空用原文，否则回缺省。
func Str(raw, def string) string {
	if raw = strings.TrimSpace(raw); raw != "" {
		return raw
	}
	return def
}

// Flag 是最常见的开关口径：空回缺省；0/false/no/off 为关，
// 其余非空值为开（大小写不敏感、去空白）。
func Flag(raw string, def bool) bool {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return def
	}
	switch raw {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// FlagStrict 是 missingepisodes/relay 的口径：只认已知真/假集，
// 未知值回缺省（空也回缺省）。
func FlagStrict(raw string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}

// FlagTruthyOnly 是 readapi 的口径：空回缺省；只认真集为开，
// 其余非空值（含未知词）为关。
func FlagTruthyOnly(raw string, def bool) bool {
	if strings.TrimSpace(raw) == "" {
		return def
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// FlagDefaultStr 是 biz admindash 的口径：缺省以字符串给出，
// 原始值为空时先落缺省串再按 Flag 的假集判定（缺省串为空
// 时结果为开，与原实现一致）。
func FlagDefaultStr(raw, def string) bool {
	v := raw
	if v == "" {
		v = def
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// FlagPresent 是 proto s5 的口径：区分「未设置」与「设置为空」——
// 未设置回缺省，设置为空为关。
func FlagPresent(raw string, present, def bool) bool {
	v := raw
	if !present {
		if def {
			v = "1"
		} else {
			v = "0"
		}
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "0", "false", "no", "off", "":
		return false
	}
	return true
}

// FlagOffSet 是 mergeversions 的口径：缺省以字符串给出、getenv
// 可为 nil，值（小写去空白后）命中 offSet 任一为关、其余为开。
func FlagOffSet(getenv func(string) string, key, def string, offSet ...string) bool {
	v := def
	if getenv != nil {
		if got := getenv(key); got != "" {
			v = got
		}
	}
	lv := strings.ToLower(strings.TrimSpace(v))
	for _, off := range offSet {
		if lv == off {
			return false
		}
	}
	return true
}

// FlagZeroOnly 是 enrich 的口径：空回缺省；只有恰为 "0" 才关
// （不去空白、不分大小写处理，与原实现一致）。
func FlagZeroOnly(raw string, def bool) bool {
	if raw == "" {
		return def
	}
	return raw != "0"
}

// FlagPresentLookup 是 FlagPresent 的 os.LookupEnv 版（proto s5
// envOnS5 原口径）：未设置回缺省，设置为空为关。
func FlagPresentLookup(name string, def bool) bool {
	raw, present := os.LookupEnv(name)
	return FlagPresent(raw, present, def)
}
