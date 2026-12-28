// 「未开通被误报登录已过期」整套回归契约（2026-12-27）：
// 运行：cd user_frontend && node tests/loginExpiredRegression.test.mjs
// 背景：admin（未开通、无订阅、无 Emby token）在概览点「前往流媒体」→ /library → /media，
// /emby/* 全 401；api/index.ts 却把 401 全当门户会话过期：反复调 /api/user/auth/refresh
// （200），再用 toUserMessage(401) 显示「登录已过期，请重新登录后继续」+「重试」；
// 底栏五页签毫无作用且回不到概览；文案「续费订阅」写死在未开通卡下；概览深/片库浅割裂。
// 本文件是源码契约检查（形态活在 .vue / 拦截器接线里，纯模块单测覆盖不到的部分）。
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..')
const read = (p) => readFileSync(join(ROOT, p), 'utf8')

let passed = 0
function check(name, cond, extra) {
  assert.ok(cond, extra ? `${name}: ${extra}` : name)
  passed += 1
  console.log(`PASS ${name}`)
}

/* ---------- 1) 401 分流：Emby 协议不刷 JWT、不映射登录过期 ---------- */
const apiIndex = read('src/api/index.ts')
const embySkipAt = apiIndex.indexOf('if (isEmbyProtocolUrl(originalRequest.url))')
const refreshAt = apiIndex.indexOf('if (error.response?.status === 401 && !originalRequest._retry)')
check('api/index.ts 引入 isEmbyProtocolUrl', apiIndex.includes("import { isEmbyProtocolUrl } from '@/utils/embyAccess'"))
check('api/index.ts 在 401 刷新之前短路 Emby 协议请求', embySkipAt !== -1 && refreshAt !== -1 && embySkipAt < refreshAt)
check('api/index.ts 会话过期踢登录带 redirect 回原页', apiIndex.includes('window.location.href = `/login?redirect=${encodeURIComponent(back)}`'))

const toUserMessage = read('src/utils/toUserMessage.ts')
check('toUserMessage 401 分流：Emby 协议 → embyAccessDenied，不落 sessionExpired', toUserMessage.includes('isEmbyProtocolRequest(e?.config) || isEmbyProtocolError(e)') && toUserMessage.includes('? toastSystem.embyAccessDenied'))
const toastMessages = read('src/constants/toastMessages.ts')
check('toastMessages 有 embyAccessDenied 且不含「登录已过期」', /embyAccessDenied:\s*'[^']+'/.test(toastMessages) && !/embyAccessDenied:[^\n]*登录已过期/.test(toastMessages))

/* ---------- 2) api/emby.ts：账号卡访问态 + Emby 401 归类 ---------- */
const emby = read('src/api/emby.ts')
check('emby.ts 读 view_permission.granted 定访问态', emby.includes("view_permission?.granted === true ? 'granted' : 'denied'"))
check('emby.ts 导出 refreshEmbyAccessCard / useEmbyAccessState / useEmbyAccessEpoch', emby.includes('export async function refreshEmbyAccessCard') && emby.includes('export function useEmbyAccessState') && emby.includes('export function useEmbyAccessEpoch'))
check('emby.ts 有 EmbyAccessError（denied / rejected）', emby.includes('export class EmbyAccessError') && emby.includes("EMBY_UNAUTHORIZED_CODE") && emby.includes("'denied'") && emby.includes("'rejected'"))
check('emby.ts 请求统一经 withEmbyAccess 包裹', ['embyGet', 'embyPost', 'embyDelete'].every((fn) => new RegExp(`function ${fn}<T>[\\s\\S]{0,160}withEmbyAccess`).test(emby)))
check('emby.ts denied→granted 时自增 epoch', emby.includes("if (prev === 'denied' && next === 'granted') embyAccessEpochRef.value += 1"))
check('emby.ts 账号卡世代守卫：登出后在途旧卡不得落地串号', emby.includes('cardGeneration') && /resetEmbyBaseUrl[\s\S]{0,200}cardGeneration \+= 1/.test(emby) && emby.includes('gen !== cardGeneration'))

/* ---------- 3) StreamShell：未开通门禁 + 收起底栏 ---------- */
const shell = read('src/components/stream/StreamShell.vue')
check('StreamShell 引入 StreamAccessGate 与访问态', shell.includes("import StreamAccessGate from './StreamAccessGate.vue'") && shell.includes('useEmbyAccessState'))
check('StreamShell gateActive 以 denied 为准', /gateActive = computed\(\(\) => userStore\.isLoggedIn && embyAccess\.value === 'denied'\)/.test(shell))
check('StreamShell 门禁态渲染 StreamAccessGate 而非片库内容', /<StreamAccessGate v-if="gateActive" \/>/.test(shell) && /<main v-else-if="contentReady"/.test(shell))
check('StreamShell 门禁态/错误态不渲染片库底栏', /<StreamBottomNav v-if="!gateActive && !navHidden" \/>/.test(shell))
check('StreamShell 空访问态时复核账号卡', shell.includes('refreshEmbyAccessCard()'))
check('StreamShell 挂载时复位底栏收起', shell.includes('navHidden.value = false'))

const gate = read('src/components/stream/StreamAccessGate.vue')
check('门禁页含未开通/已到期两态文案', gate.includes('开通订阅，解锁片库') && gate.includes('会员已到期'))
check('门禁页主按钮文案走 primaryPlanCta', gate.includes("import { primaryPlanCta } from '@/utils/subscriptionCta'") && gate.includes('primaryPlanCta({'))
check('门禁页给去开通/续费主钮 + 返回概览 + 活动胶囊 + 刷新权限', gate.includes('to="/game/account/subscribe"') && gate.includes('to="/game/account"') && gate.includes('EventsEntryCapsule') && gate.includes('refreshEmbyAccessCard'))
check('门禁页不报「登录已过期」', !gate.replace(/<!--[\s\S]*?-->/g, '').replace(/\/\*[\s\S]*?\*\//g, '').includes('登录已过期'))

/* ---------- 4) MediaDetailView：错误分态 + 安全区 + 收底栏 ---------- */
const detail = read('src/views/panel/MediaDetailView.vue')
check('详情页按 classifyStreamLoadError 分态', detail.includes('classifyStreamLoadError(err)') && detail.includes("errorKind === 'not_subscribed'") && detail.includes("errorKind === 'session_expired'"))
check('详情页真登录过期给「重新登录」+ redirect 回原页', detail.includes('重新登录') && detail.includes('window.location.href = `/login?redirect=${encodeURIComponent(back)}`'))
check('详情页未开通给开通主钮（detailPlanCta）+ 返回概览', detail.includes('detailPlanCta') && detail.includes('to="/game/account/subscribe"') && detail.includes('返回概览'))
check('详情页错误态也投放菜单胶囊（可回用户中心）', /<DetailTopPill menu close-label="打开用户菜单" \/>/.test(detail))
check('详情页错误态收起片库底栏', detail.includes('setStreamNavHidden(kind !== \'none\')') && detail.includes('setStreamNavHidden(false)'))
check('详情页移动端错误态补安全区顶部留白（不被 .md-wrap 简写抹掉）', /\.md-wrap\.md-state\s*\{[\s\S]{0,200}padding-top:\s*calc\(env\(safe-area-inset-top, 0px\) \+ 120px\)/.test(detail) && /\.md-wrap\.md-state\s*\{[\s\S]{0,120}padding-top:\s*calc\(env\(safe-area-inset-top, 0px\) \+ 84px\)/.test(detail))

/* ---------- 5) 概览：按钮文案按状态 + 前往流媒体落点 ---------- */
const pc = read('src/views/game/PersonalCenterView.vue')
check('概览主按钮不再写死「续费订阅」，改走 planCta', pc.includes('{{ planCta }}') && !/>\s*续费订阅\s*</.test(pc))
check('概览 planCta 走 primaryPlanCta（active/expired/hasHistory）', /const planCta = computed\(\(\) =>\s*primaryPlanCta\(\{[\s\S]*?active: activeSub\.value !== null[\s\S]*?expired: expiredSub\.value !== null[\s\S]*?hasHistory: subStore\.subscriptions\.length > 0/.test(pc))
check('概览两处「前往流媒体」改指 /library（不再落官网首页）', !pc.includes(":to=\"{ name: 'home' }\">前往流媒体") && (pc.match(/to="\/library">前往流媒体/g) || []).length === 2)

/* ---------- 6) 主题割裂：router 缺省与 useTheme/index.html 一致（light） ---------- */
const routerSrc = read('src/router/index.ts')
const useTheme = read('src/composables/useTheme.ts')
check('useTheme 导出共享读偏好/解析函数', useTheme.includes('export function readStoredThemePreference') && useTheme.includes('export function resolveThemePreference'))
check('router restoreUserTheme 不再自带 dark 缺省', !routerSrc.includes("let pref = 'dark'") && routerSrc.includes('readStoredThemePreference()') && routerSrc.includes('resolveThemePreference(pref, systemLight)'))

/* ---------- 7) 购买后当场放行 + 缓存隔离 ---------- */
const plans = read('src/views/game/SubscriptionPlansView.vue')
check('订阅页购买成功后刷新访问卡/用户/订阅 store', plans.includes('refreshEmbyAccessCard()') && plans.includes('useUserStore().fetchUser()') && plans.includes('useSubscriptionStore().refresh()'))
const app = read('src/App.vue')
check('App.vue 缓存 key 带上访问态 epoch（开通后片库页重新挂载）', app.includes('embyAccessEpoch') && app.includes('viewCacheKey'))
check('App.vue 预热跳过未开通/未就绪（不再白打一堆 /emby 401）', app.includes("getEmbyAccessState() !== 'granted'"))

console.log(`\nRESULT: PASS (${passed} 项)`)
