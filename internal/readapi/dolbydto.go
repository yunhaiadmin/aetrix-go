package readapi

import "strconv"

// 杜比/色彩 DTO 字段（2026-12-12 杜比参数全链）：第三方客户端
// （Senplayer 等）显示具体杜比参数读的是 Emby 的
// ExtendedVideoType/ExtendedVideoSubType/
// ExtendedVideoSubTypeDescription/DolbyVisionLevel/CodecTag/
// ColorPrimaries/ColorSpace/ColorTransfer；Jellyfin 口径另有
// VideoRangeType 与 Dv* 原始字段。两种口径都发，有值才发，
// 存量未重探的行（新列全 NULL）只按 video_range 派生粗粒度值。
//
// 枚举口径出处：Emby 官方 MediaStream 参考（ExtendedVideoTypes /
// ExtendedVideoSubTypes 枚举与描述文案）；Jellyfin
// MediaStream.GetVideoColorRange 的 VideoRangeType 映射
// （profile 5→DOVI、7→DOVIWithEL、8 按兼容层 id 分
// HDR10/HLG/SDR、10 同 8 且兼容 0→DOVI）。

// doviSubTypeDesc 是 Emby ExtendedVideoSubTypes 中杜比项的
// 枚举名→描述（键为 profile*10+兼容层 id）。
var doviSubTypeDesc = map[int64]string{
	2:  "Profile 0.2 (SDR)",
	10: "Profile 1.0",
	22: "Profile 2.2 (SDR)",
	30: "Profile 3.0",
	42: "Profile 4.2 (SDR)",
	50: "Profile 5.0",
	61: "Profile 6.1 (HDR10 compatible)",
	76: "Profile 7.6 (Bluray)",
	81: "Profile 8.1 (HDR10 compatible)",
	82: "Profile 8.2 (SDR)",
	83: "Profile 8.3",
	84: "Profile 8.4 (HLG compatible)",
	85: "Profile 8.5",
	92: "Profile 9.2 (SDR)",
}

// applyDolbyDTO 给视频流 DTO 补杜比/色彩字段（有值才发）。
func applyDolbyDTO(dto M, st *Stream) {
	if v := strVal(st.CodecTag); v != "" {
		dto["CodecTag"] = v
	}
	if v := strVal(st.ColorPrimaries); v != "" {
		dto["ColorPrimaries"] = v
	}
	if v := strVal(st.ColorSpace); v != "" {
		dto["ColorSpace"] = v
	}
	if v := strVal(st.ColorTransfer); v != "" {
		dto["ColorTransfer"] = v
	}
	vr := strVal(st.VideoRange)
	isDovi := st.DvProfile != nil || vr == "DolbyVision"
	hdr10plus := st.Hdr10Plus != nil && *st.Hdr10Plus
	switch {
	case isDovi:
		dto["ExtendedVideoType"] = "DolbyVision"
		dto["VideoRangeType"] = doviRangeType(st)
		if st.DvProfile != nil && st.DvBlCompatID != nil {
			key := *st.DvProfile*10 + *st.DvBlCompatID
			if desc, ok := doviSubTypeDesc[key]; ok {
				dto["ExtendedVideoSubType"] = "DoviProfile" + pad2(key)
				dto["ExtendedVideoSubTypeDescription"] = desc
			}
		}
	case hdr10plus:
		dto["ExtendedVideoType"] = "Hdr10Plus"
		dto["ExtendedVideoSubType"] = "Hdr10Plus0"
		dto["ExtendedVideoSubTypeDescription"] = "HDR 10+"
		dto["VideoRangeType"] = "HDR10Plus"
	case vr == "HDR10":
		dto["ExtendedVideoType"] = "Hdr10"
		dto["ExtendedVideoSubType"] = "Hdr10"
		dto["ExtendedVideoSubTypeDescription"] = "HDR 10"
		dto["VideoRangeType"] = "HDR10"
	case vr == "HLG":
		dto["ExtendedVideoType"] = "HyperLogGamma"
		dto["ExtendedVideoSubType"] = "HyperLogGamma"
		dto["ExtendedVideoSubTypeDescription"] = "HLG"
		dto["VideoRangeType"] = "HLG"
	case vr == "SDR":
		dto["ExtendedVideoType"] = "None"
		dto["ExtendedVideoSubType"] = "None"
		dto["VideoRangeType"] = "SDR"
	}
	if st.DvLevel != nil {
		dto["DolbyVisionLevel"] = *st.DvLevel
		dto["DvLevel"] = *st.DvLevel
	}
	if st.DvVersionMajor != nil {
		dto["DvVersionMajor"] = *st.DvVersionMajor
	}
	if st.DvVersionMinor != nil {
		dto["DvVersionMinor"] = *st.DvVersionMinor
	}
	if st.DvProfile != nil {
		dto["DvProfile"] = *st.DvProfile
	}
	if st.DvRpuPresent != nil {
		dto["RpuPresentFlag"] = *st.DvRpuPresent
	}
	if st.DvElPresent != nil {
		dto["ElPresentFlag"] = *st.DvElPresent
	}
	if st.DvBlPresent != nil {
		dto["BlPresentFlag"] = *st.DvBlPresent
	}
	if st.DvBlCompatID != nil {
		dto["DvBlSignalCompatibilityId"] = *st.DvBlCompatID
	}
}

// doviRangeType 按 Jellyfin 口径由 profile＋兼容层 id 派生
// VideoRangeType；profile 未知（存量只知 DolbyVision）或表外
// 组合回 "DOVI"（推定：不用 Jellyfin 的 DOVIInvalid，客户端
// 会把 Invalid 当非杜比隐藏，反而丢信息）。
func doviRangeType(st *Stream) string {
	if st.DvProfile == nil {
		return "DOVI"
	}
	compat := int64(-1)
	if st.DvBlCompatID != nil {
		compat = *st.DvBlCompatID
	}
	switch *st.DvProfile {
	case 5:
		return "DOVI"
	case 7:
		return "DOVIWithEL"
	case 8, 10:
		switch compat {
		case 1:
			return "DOVIWithHDR10"
		case 4:
			return "DOVIWithHLG"
		case 2:
			return "DOVIWithSDR"
		case 0:
			if *st.DvProfile == 10 {
				return "DOVI"
			}
		}
	}
	return "DOVI"
}

// pad2 把子类型键补成两位（DoviProfile02 等）。
func pad2(n int64) string {
	s := strconv.FormatInt(n, 10)
	if len(s) == 1 {
		return "0" + s
	}
	return s
}
