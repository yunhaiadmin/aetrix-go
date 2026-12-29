// useInView 回归（2026-12-29，前端真按需加载）：
// - 无 IntersectionObserver 安全降级 inView=true
// - 同一套 rootMargin/threshold 共用一只 IntersectionObserver
// - 进入视口后 once=true 退订；once=false 可来回切换
// - 组件卸载（effectScope stop）退订，池清空即 disconnect
// 运行：cd user_frontend && node --experimental-strip-types tests/useInView.test.mjs
import assert from 'node:assert'
import { effectScope, nextTick, shallowRef } from 'vue'

// 目标元素用 shallowRef：真 DOM 元素不会被 Vue 包成响应式代理，测试的假元素同理

const { useInView, IN_VIEW_ROOT_MARGIN } = await import('../src/composables/useInView.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, `${name}: ${JSON.stringify(actual)} !== ${JSON.stringify(expected)}`)
  passed += 1
  console.log(`PASS ${name}`)
}
function ok(name, cond) {
  assert.ok(cond, name)
  passed += 1
  console.log(`PASS ${name}`)
}

class FakeIO {
  static instances = []
  constructor(cb, options) {
    this.cb = cb
    this.options = options
    this.observed = new Set()
    this.disconnected = false
    FakeIO.instances.push(this)
  }
  observe(el) {
    this.observed.add(el)
  }
  unobserve(el) {
    this.observed.delete(el)
  }
  disconnect() {
    this.observed.clear()
    this.disconnected = true
  }
  emit(target, isIntersecting) {
    this.cb([{ target, isIntersecting, intersectionRatio: isIntersecting ? 1 : 0 }])
  }
}

const origIO = globalThis.IntersectionObserver

/* ---------------- 1. 无 IntersectionObserver：安全降级立即可见 ---------------- */
{
  delete globalThis.IntersectionObserver
  const scope = effectScope()
  let v
  scope.run(() => {
    const el = shallowRef(null)
    v = useInView(el)
  })
  check('无 IO 时立即降级 inView=true', v.value, true)
  scope.stop()
}

globalThis.IntersectionObserver = FakeIO
FakeIO.instances = []

/* ---------------- 2. 观察者门控 + 共用池 ---------------- */
const scope = effectScope()
const el1 = shallowRef(null)
const el2 = shallowRef(null)
let v1
let v2
scope.run(() => {
  v1 = useInView(el1)
  v2 = useInView(el2)
})
await nextTick()
check('初始不可见', v1.value, false)
check('target 未挂载前不 observe', FakeIO.instances.length, 0)

const fakeEl1 = { id: 1 }
el1.value = fakeEl1
await nextTick()
check('挂载后建观察者', FakeIO.instances.length, 1)
const io = FakeIO.instances[0]
check('默认提前量纵向 200px / 横向 180px', io.options.rootMargin, IN_VIEW_ROOT_MARGIN)
check('默认提前量具体值', IN_VIEW_ROOT_MARGIN, '200px 180px')
check('threshold 0', io.options.threshold, 0)
ok('已 observe 元素', io.observed.has(fakeEl1))
check('尚未进入视口：不可见', v1.value, false)

const fakeEl2 = { id: 2 }
el2.value = fakeEl2
await nextTick()
check('第二张卡复用同一只 IntersectionObserver', FakeIO.instances.length, 1)
check('两只元素都在观察', io.observed.size, 2)

io.emit(fakeEl1, false)
await nextTick()
check('isIntersecting=false 保持不可见', v1.value, false)

io.emit(fakeEl1, true)
await nextTick()
check('进入视口 → 可见', v1.value, true)
ok('once 命中后立即 unobserve 自己', !io.observed.has(fakeEl1))
check('其它卡不受影响', v2.value, false)
ok('池未空不 disconnect', !io.disconnected && io.observed.has(fakeEl2))

io.emit(fakeEl2, true)
await nextTick()
check('第二张卡进入视口 → 可见', v2.value, true)
ok('池空后 observer.disconnect', io.disconnected)
check('池空后观察集合为空', io.observed.size, 0)

/* ---------------- 3. 池清空后新卡会新建观察者 ---------------- */
const el3 = shallowRef(null)
await nextTick()
el3.value = { id: 3 }
const scope3 = effectScope()
let v3
scope3.run(() => {
  v3 = useInView(el3)
})
await nextTick()
check('新卡建新观察者', FakeIO.instances.length, 2)
check('卸载前仍在观察', FakeIO.instances[1].observed.size, 1)
scope3.stop()
await nextTick()
check('作用域停止即退订', FakeIO.instances[1].observed.size, 0)
ok('退订后池空 disconnect', FakeIO.instances[1].disconnected)
check('卸载后仍不可见', v3.value, false)
scope.stop()

/* ---------------- 4. once=false 可来回切换 + 自定义 rootMargin ---------------- */
{
  const s = effectScope()
  const el = shallowRef(null)
  let v
  s.run(() => {
    v = useInView(el, { rootMargin: '0px 180px', threshold: 0.1, once: false })
  })
  el.value = { id: 4 }
  await nextTick()
  const io4 = FakeIO.instances[FakeIO.instances.length - 1]
  check('自定义 rootMargin 透传', io4.options.rootMargin, '0px 180px')
  check('自定义 threshold 透传', io4.options.threshold, 0.1)
  io4.emit(el.value, true)
  await nextTick()
  check('once=false 进入可见', v.value, true)
  ok('once=false 进入后仍保留观察', io4.observed.has(el.value))
  io4.emit(el.value, false)
  await nextTick()
  check('once=false 离开后回到不可见', v.value, false)
  s.stop()
}

/* ---------------- 5. 模板 ref 换成新元素：跟随重挂观察 ---------------- */
{
  FakeIO.instances = []
  const s = effectScope()
  const el = shallowRef(null)
  let v
  s.run(() => {
    v = useInView(el)
  })
  const a = { id: 'a' }
  const b = { id: 'b' }
  el.value = a
  await nextTick()
  const io5 = FakeIO.instances[0]
  ok('先观察 a', io5.observed.has(a))
  el.value = b
  await nextTick()
  ok('换元素后退订 a', !io5.observed.has(a))
  // 池已空重建了一只观察者：新元素被新观察者接住
  const io5b = FakeIO.instances[FakeIO.instances.length - 1]
  ok('换元素后观察 b', io5b.observed.has(b))
  io5b.emit(b, true)
  await nextTick()
  check('新元素进入视口 → 可见', v.value, true)
  s.stop()
}

globalThis.IntersectionObserver = origIO
console.log(`\nALL PASS (${passed})`)
