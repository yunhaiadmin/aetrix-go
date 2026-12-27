// Emby 协议 401 与门户会话 401 分流回归（2026-12-27 线上「未开通被误报登录已过期」）：
// 运行：cd user_frontend && node --experimental-strip-types tests/embyAccess.test.mjs
// 口径：/emby/* 的 401 是 Emby token 无效（未开通账号没有 token），不是登录过期；
// 只有门户 /api/* 的 401 才归 session_expired。
import assert from 'node:assert'

const {
  EMBY_UNAUTHORIZED_CODE,
  isEmbyProtocolUrl,
  isEmbyProtocolRequest,
  isEmbyProtocolError,
  isEmbyProtocol401,
  isPortal401,
  classifyStreamLoadError,
} = await import('../src/utils/embyAccess.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

const httpError = (status, url) => ({ response: { status }, config: { url } })

// ---- URL 识别 ----
check('相对 /emby/ 是 Emby 协议', isEmbyProtocolUrl('/emby/Items/abc'), true)
check('带域名绝对地址 /emby/ 是 Emby 协议', isEmbyProtocolUrl('https://www.aetrix.love/emby/Users/me/Views'), true)
check('分离部署 EA 前缀域名仍是 Emby 协议', isEmbyProtocolUrl('https://ea.example.com/emby/Items/1?api_key=x'), true)
check('/emby 本身算 Emby 协议', isEmbyProtocolUrl('/emby'), true)
check('门户 /api/user/emby/server 不是 Emby 协议', isEmbyProtocolUrl('/api/user/emby/server'), false)
check('空串/非字符串不是 Emby 协议', [isEmbyProtocolUrl(''), isEmbyProtocolUrl(null), isEmbyProtocolUrl(123)], [false, false, false])

// ---- 请求/错误分类 ----
check('config.url 指向 /emby/ 即 Emby 请求', isEmbyProtocolRequest({ url: '/emby/Items/1' }), true)
check('config.url 指向 /api/ 不是 Emby 请求', isEmbyProtocolRequest({ url: '/api/user/auth/me' }), false)
check('Emby 401 是 Emby 协议 401', isEmbyProtocol401(httpError(401, '/emby/Items/1')), true)
check('门户 401 不是 Emby 协议 401', isEmbyProtocol401(httpError(401, '/api/user/auth/me')), false)
check('500 不是 Emby 协议 401', isEmbyProtocol401(httpError(500, '/emby/Items/1')), false)
check('Emby 401 属 isEmbyProtocolError', isEmbyProtocolError(httpError(401, '/emby/Items/1')), true)
check('EmbyAccessError 标记属 isEmbyProtocolError', isEmbyProtocolError({ code: EMBY_UNAUTHORIZED_CODE }), true)
check('门户 401 不属 isEmbyProtocolError', isEmbyProtocolError(httpError(401, '/api/user/auth/me')), false)
check('门户 401 是 isPortal401', isPortal401(httpError(401, '/api/user/auth/me')), true)
check('Emby 401 不是 isPortal401', isPortal401(httpError(401, '/emby/Items/1')), false)

// ---- 流媒体页错误分类 ----
check('Emby 归类 denied → not_subscribed', classifyStreamLoadError({ isEmbyUnauthorized: true, embyAccess: 'denied' }), 'not_subscribed')
check('Emby 归类 rejected → emby_unavailable', classifyStreamLoadError({ isEmbyUnauthorized: true, embyAccess: 'rejected' }), 'emby_unavailable')
check('门户 401 → session_expired', classifyStreamLoadError(httpError(401, '/api/user/auth/me')), 'session_expired')
check('未归类的 Emby 401 → not_subscribed（兜底不当登录过期）', classifyStreamLoadError(httpError(401, '/emby/Items/1')), 'not_subscribed')
check('网络错误 → other', classifyStreamLoadError({ code: 'ERR_NETWORK', message: 'Network Error' }), 'other')
check('空错误 → other', classifyStreamLoadError(null), 'other')

console.log(`\n${passed} passed`)
