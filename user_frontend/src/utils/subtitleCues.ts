/**
 * WebVTT 字幕解析（原生 <video> 副字幕叠层，2026-12-14）。
 *
 * 背景：HTML 规范里同一条 <video> 同时只许一条 textTrack 处于 showing
 * ——给第二条设 showing 会把第一条打回 hidden（浏览器按「最近一条」渲染）。
 * 所以原生路只挂一条 <track>（主字幕），副字幕由本模块解析 VTT 后用
 * 一层文本叠层按 currentTime 渲染，两轨才真的同时出现。软解路
 * （AVPlayer）有自己的双轨渲染，不走这里。
 *
 * 解析口径：只做播放器实际用得到的部分——cue 的起止时间与文本；
 * WEBVTT/NOTE/STYLE/REGION 头、cue 标识行、时间行后的定位参数都跳过；
 * 文本里的 <c>/<v>/<i>/<b> 之类内联标签剥掉（叠层是纯文本，不执行
 * VTT 标记），常见实体反转义。坏块一律跳过，不抛错——字幕坏了不许
 * 打断播放。
 *
 * 运行：cd user_frontend && node tests/subtitleCues.test.mjs
 */

export interface SubtitleCue {
  /** 起（秒，含） */
  start: number
  /** 止（秒，含） */
  end: number
  /** 纯文本（多行用 \n 连接） */
  text: string
}

const TIMESTAMP_RE = /(?:(\d+):)?(\d{1,2}):(\d{1,2})[.,](\d{1,3})/

function parseTimestamp(raw: string): number | null {
  const m = TIMESTAMP_RE.exec(raw.trim())
  if (!m) return null
  const h = m[1] ? Number(m[1]) : 0
  const min = Number(m[2])
  const sec = Number(m[3])
  const frac = m[4] ? Number(m[4].padEnd(3, '0')) / 1000 : 0
  if (![h, min, sec, frac].every(Number.isFinite)) return null
  return h * 3600 + min * 60 + sec + frac
}

function decodeEntities(s: string): string {
  return s
    .replace(/&nbsp;/gi, ' ')
    .replace(/&lt;/gi, '<')
    .replace(/&gt;/gi, '>')
    .replace(/&quot;/gi, '"')
    .replace(/&#39;/g, "'")
    .replace(/&amp;/gi, '&')
}

function plainText(lines: string[]): string {
  return decodeEntities(
    lines
      .join('\n')
      .replace(/<[^>]*>/g, '')
      .replace(/\r/g, '')
      .trim(),
  )
}

/** VTT 文本 → 按起点排序的 cue 列表；空/坏输入返回 []。 */
export function parseVttCues(raw: string | null | undefined): SubtitleCue[] {
  if (!raw || typeof raw !== 'string') return []
  const text = raw.replace(/^\uFEFF/, '').replace(/\r\n?/g, '\n')
  if (!/^\s*WEBVTT/.test(text)) return []
  const blocks = text.split(/\n{2,}/)
  const cues: SubtitleCue[] = []
  for (const block of blocks) {
    const lines = block.split('\n').filter((l) => l.trim() !== '')
    if (lines.length === 0) continue
    const head = lines[0].trim()
    if (/^(WEBVTT|NOTE|STYLE|REGION)\b/i.test(head)) continue
    const timingAt = lines.findIndex((l) => l.includes('-->'))
    if (timingAt < 0) continue
    const [rawStart, rawEnd] = lines[timingAt].split('-->')
    const start = parseTimestamp(rawStart || '')
    const end = parseTimestamp(rawEnd || '')
    if (start === null || end === null || end <= start) continue
    const body = plainText(lines.slice(timingAt + 1))
    if (!body) continue
    cues.push({ start, end, text: body })
  }
  cues.sort((a, b) => a.start - b.start)
  return cues
}

/** 某时刻正在显示的 cue（多条同显时全部合成一条文本，换行连接）。 */
export function activeCueText(
  cues: readonly SubtitleCue[] | null | undefined,
  seconds: number,
): string {
  if (!Array.isArray(cues) || cues.length === 0) return ''
  if (!Number.isFinite(seconds) || seconds < 0) return ''
  let found = ''
  for (const c of cues) {
    if (c.start > seconds) break
    if (c.end > seconds) found = found ? `${found}\n${c.text}` : c.text
  }
  return found
}
