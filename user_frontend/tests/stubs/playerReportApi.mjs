// '@/api/webPlayer' 上报桩：记录每次调用，供 usePlaybackReport 单测断言。
export const calls = {
  playing: [],
  progress: [],
  stopped: [],
  beacon: [],
}
let failStopped = false

export function __reset() {
  calls.playing.length = 0
  calls.progress.length = 0
  calls.stopped.length = 0
  calls.beacon.length = 0
  failStopped = false
}
export function __failStopped(v) {
  failStopped = v
}

export function reportPlaying(payload, line) {
  calls.playing.push({ payload, line })
  return Promise.resolve()
}
export function reportProgress(payload, paused, line) {
  calls.progress.push({ payload, paused, line })
  return Promise.resolve()
}
export function reportStopped(payload, line) {
  calls.stopped.push({ payload, line })
  return failStopped ? Promise.reject(new Error('stopped failed')) : Promise.resolve()
}
export function reportStoppedBeacon(payload, line) {
  calls.beacon.push({ payload, line })
}
