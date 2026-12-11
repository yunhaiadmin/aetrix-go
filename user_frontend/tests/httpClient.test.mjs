// fetch 版 HTTP 客户端回归（批16 axios 剥离）：错误形状/拦截器/超时/取消
// 必须与 axios 时代一致，调用方（toUserMessage、401 刷新）零改动。
// 运行：cd user_frontend && node tests/httpClient.test.mjs
import assert from 'node:assert'

const { createHttpClient, HttpError, isHttpError } = await import('../src/utils/http.ts')

let passed = 0
function check(name, actual, expected) {
  assert.deepStrictEqual(actual, expected, name)
  passed += 1
  console.log(`PASS ${name}`)
}

function jsonResponse(status, obj) {
  return new Response(JSON.stringify(obj), {
    status,
    headers: { 'Content-Type': 'application/json' },
  })
}

// 1. 成功：裸客户端回 {data,status}；拦截器可改写返回值（api 层回 data 本体）
{
  const calls = []
  const client = createHttpClient({
    baseURL: '/api',
    timeout: 30000,
    headers: { 'Content-Type': 'application/json' },
    fetchFn: async (url, init) => {
      calls.push({ url, init })
      return jsonResponse(200, { ok: 1 })
    },
  })
  client.interceptors.request.use((cfg) => {
    cfg.headers.Authorization = 'Bearer t'
    return cfg
  })
  const res = await client.get('/x', { params: { a: 1, b: null, c: '中文', d: [1, 2] } })
  check('bare get data', res.data, { ok: 1 })
  check('bare get status', res.status, 200)
  check('baseURL+params 拼接', calls[0].url, '/api/x?a=1&c=%E4%B8%AD%E6%96%87&d%5B%5D=1&d%5B%5D=2')
  check('auth 头注入', calls[0].init.headers.Authorization, 'Bearer t')

  const api = createHttpClient({ fetchFn: async () => jsonResponse(200, { code: 200, data: { v: 2 } }) })
  api.interceptors.response.use((r) => (r.data?.code === 200 ? r.data.data : r.data))
  check('response 拦截器改写', await api.post('/y', { n: 1 }), { v: 2 })
}

// 2. HTTP 错误：message/code/response/config 与 axios 同形
{
  const client = createHttpClient({
    fetchFn: async () => jsonResponse(403, { detail: { code: 'TG_NOT_BOUND', message: 'x' } }),
  })
  const err = await client.get('/z').then(() => null, (e) => e)
  check('isHttpError', isHttpError(err), true)
  check('http err message', err.message, 'Request failed with status code 403')
  check('http err code', err.code, 'ERR_BAD_REQUEST')
  check('http err status', err.response.status, 403)
  check('http err detail', err.response.data.detail.code, 'TG_NOT_BOUND')
  check('http err config url', err.config.url, '/z')
  check('instanceof Error', err instanceof Error, true)
  check('instanceof HttpError', err instanceof HttpError, true)
}

// 3. 网络错误 / 超时 / 取消：code 与 message 对齐 axios
{
  const net = createHttpClient({ fetchFn: async () => { throw new TypeError('fetch failed') } })
  const e1 = await net.get('/a').then(() => null, (e) => e)
  check('network code', e1.code, 'ERR_NETWORK')
  check('network message', e1.message, 'Network Error')
  check('network no response', e1.response, undefined)

  const slow = createHttpClient({
    timeout: 20,
    fetchFn: (url, init) => new Promise((_, reject) => {
      init.signal.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')))
    }),
  })
  const e2 = await slow.get('/a').then(() => null, (e) => e)
  check('timeout code', e2.code, 'ECONNABORTED')
  check('timeout message', e2.message, 'timeout of 20ms exceeded')

  const ctrl = new AbortController()
  const cancellable = createHttpClient({
    fetchFn: (url, init) => new Promise((_, reject) => {
      init.signal.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')))
    }),
  })
  const p = cancellable.get('/a', { signal: ctrl.signal }).then(() => null, (e) => e)
  ctrl.abort()
  const e3 = await p
  check('cancel code', e3.code, 'ERR_CANCELED')
  check('cancel name', e3.name, 'CanceledError')
}

// 4. FormData 不带手写 Content-Type（浏览器自动 boundary）；JSON 体自动序列化
{
  const seen = []
  const client = createHttpClient({
    headers: { 'Content-Type': 'application/json' },
    fetchFn: async (url, init) => { seen.push(init); return jsonResponse(200, {}) },
  })
  const fd = new FormData()
  fd.append('f', 'v')
  await client.post('/up', fd, { headers: { 'Content-Type': 'multipart/form-data' } })
  check('formdata 摘 content-type', 'Content-Type' in seen[0].headers, false)
  check('formdata body 原样', seen[0].body, fd)
  await client.post('/j', { a: 1 })
  check('json body 序列化', seen[1].body, '{"a":1}')
  check('json content-type', seen[1].headers['Content-Type'], 'application/json')
}

// 5. blob / 空体 / 非 JSON 文本
{
  const client = createHttpClient({
    fetchFn: async (url) => url === '/blob'
      ? new Response(new Blob(['hi']), { status: 200 })
      : url === '/empty'
        ? new Response(null, { status: 204 })
        : new Response('plain', { status: 200, headers: { 'Content-Type': 'text/plain' } }),
  })
  const blob = (await client.get('/blob', { responseType: 'blob' })).data
  check('blob 文本', await blob.text(), 'hi')
  check('204 空体', (await client.get('/empty')).data, '')
  check('非 JSON 文本原样', (await client.get('/t')).data, 'plain')
}

console.log(`\n${passed} passed`)
