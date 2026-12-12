/**
 * seek 判死保底链决策（2026-12-12《夜班工作》真机事故）。
 *
 * 现场：h264+aac 的 MKV 走强制软解，断点续播冷启动 seek 到
 * 36.52s 后时钟零推进（advanced=0.00s），看门狗同实例重试 1 次
 * 仍失败就判死甩回错误页；用户点「再试一次」原样再死一次。
 * 服务端日志证明流请求发了、206 字节也吐了（头尾+数段 5MB），
 * 卡的是播放器内部 seek，不是取流被拦。
 *
 * 保底链（播放中途可恢复错误不许把用户甩回准备页/错误页）：
 * ① 第一次判死 → 销毁实例重建，断点 seek 改为等时钟真走起来
 *    再下发（冷启动首帧即 seek 与字幕注册/play 启动竞态，推定
 *    为本次零推进的触发条件，未真机证实，标注推定）；
 * ② 延迟 seek 再判死 → 从头播放保底（能看优先于断点），人话
 *    提示一句；
 * ③ 保底用尽（从头播后拖动再判死）才上带手动重试的错误页。
 * 目标为 0 的 seek 判死没有保底意义，直接错误页。
 */

export type SeekRecoveryStage = 'none' | 'delayed-seek' | 'from-start' | 'error'

export interface SeekRecoveryDecision {
  stage: SeekRecoveryStage
  /** 保底重开的起播位置（秒） */
  atSeconds: number
  /** 给用户的人话提示（空 = 不提示） */
  notice: string
}

export function nextSeekRecovery(
  stage: SeekRecoveryStage,
  targetSeconds: number,
): SeekRecoveryDecision {
  if (!(targetSeconds > 0)) {
    return { stage: 'error', atSeconds: 0, notice: '' }
  }
  if (stage === 'none') {
    return { stage: 'delayed-seek', atSeconds: targetSeconds, notice: '' }
  }
  if (stage === 'delayed-seek') {
    return { stage: 'from-start', atSeconds: 0, notice: '断点没能恢复，已从头播放' }
  }
  return { stage: 'error', atSeconds: targetSeconds, notice: '' }
}

/** 延迟 seek：时钟走满此时长才下发断点 seek */
export const RESUME_SEEK_CLOCK_S = 1
/** 延迟 seek 等待上限：时钟一直不走也兜底下发，不无限等 */
export const RESUME_SEEK_MAX_WAIT_MS = 8000

/**
 * 断点 seek 是否该下发了：时钟已持续走满 1 秒（播放真起来了），
 * 或已等满 8 秒（时钟不走也不能把断点无限扣住，交给看门狗判）。
 */
export function shouldIssueResumeSeek(
  clockSeconds: number,
  waitedMs: number,
): boolean {
  if (clockSeconds >= RESUME_SEEK_CLOCK_S) return true
  return waitedMs >= RESUME_SEEK_MAX_WAIT_MS
}
