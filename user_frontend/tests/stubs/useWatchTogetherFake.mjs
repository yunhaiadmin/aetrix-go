// '@/composables/useWatchTogether' 桩（仅 usePlayerWatchTogetherSync 单测用）：
// 记录视图侧回调（handlers），并把房间状态（inRoom/isHost/code…）暴露给测试驱动。
import { ref } from 'vue'

export const wtFake = {
  handlers: null,
  inRoom: ref(false),
  isHost: ref(false),
  code: ref(''),
  members: ref([]),
  busy: ref(false),
  lastError: ref(null),
  calls: {
    createRoom: [],
    joinRoom: [],
    leave: 0,
    dissolve: 0,
    sendEvent: [],
    sendState: [],
    dispose: 0,
  },
  reset() {
    this.handlers = null
    this.inRoom.value = false
    this.isHost.value = false
    this.code.value = ''
    this.members.value = []
    this.busy.value = false
    this.lastError.value = null
    this.calls = {
      createRoom: [],
      joinRoom: [],
      leave: 0,
      dissolve: 0,
      sendEvent: [],
      sendState: [],
      dispose: 0,
    }
  },
}

export function useWatchTogether(handlers) {
  wtFake.handlers = handlers
  return {
    inRoom: wtFake.inRoom,
    isHost: wtFake.isHost,
    code: wtFake.code,
    members: wtFake.members,
    busy: wtFake.busy,
    lastError: wtFake.lastError,
    createRoom: (itemId) => wtFake.calls.createRoom.push(itemId),
    joinRoom: (code) => wtFake.calls.joinRoom.push(code),
    leave: () => {
      wtFake.calls.leave += 1
      wtFake.inRoom.value = false
    },
    dissolve: () => {
      wtFake.calls.dissolve += 1
      wtFake.inRoom.value = false
    },
    sendEvent: (kind, position, playing) =>
      wtFake.calls.sendEvent.push([kind, position, playing]),
    sendState: (position, playing, rate) =>
      wtFake.calls.sendState.push([position, playing, rate]),
    dispose: () => {
      wtFake.calls.dispose += 1
    },
  }
}
