/**
 * 自研 fetch 版 HTTP 客户端（批 16 依赖剥离：替代 axios）。
 *
 * 只实现本仓实际用到的面：create({baseURL,timeout,headers})、
 * get/post/put/patch/delete、params 序列化、请求/响应拦截器、
 * responseType blob/text/arraybuffer、AbortSignal、超时。
 *
 * 错误形状与 axios 时代逐字段对齐（调用方零改动）：
 * - HTTP 非 2xx：message=`Request failed with status code N`、
 *   code=ERR_BAD_REQUEST(4xx)/ERR_BAD_RESPONSE(5xx)、
 *   response={status,data,headers}、config=原请求配置；
 * - 断网：message='Network Error'、code='ERR_NETWORK'、无 response；
 * - 超时：message=`timeout of Xms exceeded`、code='ECONNABORTED'；
 * - 主动取消：name='CanceledError'、code='ERR_CANCELED'。
 *
 * 同步纪律：admin_frontend/src/utils/http.ts 是同一份实现，改一处改两处。
 */

export interface HttpRequestConfig {
  url?: string
  method?: string
  baseURL?: string
  params?: Record<string, unknown>
  data?: unknown
  headers?: Record<string, string>
  timeout?: number
  signal?: AbortSignal
  responseType?: 'json' | 'blob' | 'text' | 'arraybuffer'
  [key: string]: unknown
}

export interface HttpResponse<T = any> {
  data: T
  status: number
  statusText: string
  headers: Record<string, string>
  config: HttpRequestConfig
}

export class HttpError extends Error {
  code?: string
  config?: HttpRequestConfig
  response?: HttpResponse
  isAxiosError = true

  constructor(
    message: string,
    opts: { code?: string; config?: HttpRequestConfig; response?: HttpResponse; name?: string } = {},
  ) {
    super(message)
    this.name = opts.name ?? 'HttpError'
    this.code = opts.code
    this.config = opts.config
    this.response = opts.response
  }
}

export function isHttpError(e: unknown): e is HttpError {
  return e instanceof HttpError || (e as { isAxiosError?: unknown } | null)?.isAxiosError === true
}

type RequestInterceptor = {
  onFulfilled?: ((config: HttpRequestConfig) => HttpRequestConfig | Promise<HttpRequestConfig>) | null
  onRejected?: ((error: unknown) => unknown) | null
}
type ResponseInterceptor = {
  onFulfilled?: ((response: HttpResponse) => unknown) | null
  onRejected?: ((error: any) => unknown) | null
}

export interface HttpClient {
  (config: HttpRequestConfig): Promise<any>
  get<T = any, R = HttpResponse<T>>(url: string, config?: HttpRequestConfig): Promise<R>
  delete<T = any, R = HttpResponse<T>>(url: string, config?: HttpRequestConfig): Promise<R>
  post<T = any, R = HttpResponse<T>>(url: string, data?: unknown, config?: HttpRequestConfig): Promise<R>
  put<T = any, R = HttpResponse<T>>(url: string, data?: unknown, config?: HttpRequestConfig): Promise<R>
  patch<T = any, R = HttpResponse<T>>(url: string, data?: unknown, config?: HttpRequestConfig): Promise<R>
  interceptors: {
    request: { use: (f?: RequestInterceptor['onFulfilled'], r?: RequestInterceptor['onRejected']) => void }
    response: { use: (f?: ResponseInterceptor['onFulfilled'], r?: ResponseInterceptor['onRejected']) => void }
  }
}

export interface HttpClientDefaults {
  baseURL?: string
  timeout?: number
  headers?: Record<string, string>
  /** 测试注入点；生产走全局 fetch。 */
  fetchFn?: typeof fetch
}

function buildURL(baseURL: string | undefined, url: string, params?: Record<string, unknown>): string {
  let full = url
  if (baseURL && !/^https?:\/\//i.test(url)) {
    full = baseURL.replace(/\/+$/, '') + '/' + url.replace(/^\/+/, '')
  }
  if (params) {
    const parts: string[] = []
    for (const [key, value] of Object.entries(params)) {
      if (value === null || value === undefined) continue
      const values = Array.isArray(value) ? value : [value]
      const name = Array.isArray(value) ? `${key}[]` : key
      for (const v of values) {
        if (v === null || v === undefined) continue
        const text = v instanceof Date ? v.toISOString() : typeof v === 'object' ? JSON.stringify(v) : String(v)
        parts.push(`${encodeURIComponent(name)}=${encodeURIComponent(text)}`)
      }
    }
    if (parts.length) {
      full += (full.includes('?') ? '&' : '?') + parts.join('&')
    }
  }
  return full
}

function isPlainObject(v: unknown): v is Record<string, unknown> {
  if (!v || typeof v !== 'object') return false
  const proto = Object.getPrototypeOf(v)
  return proto === Object.prototype || proto === null
}

export function createHttpClient(defaults: HttpClientDefaults = {}): HttpClient {
  const requestInterceptors: RequestInterceptor[] = []
  const responseInterceptors: ResponseInterceptor[] = []
  const fetchFn: typeof fetch = defaults.fetchFn ?? ((...args) => globalThis.fetch(...args))

  async function dispatch(config: HttpRequestConfig): Promise<HttpResponse> {
    const method = (config.method ?? 'get').toUpperCase()
    const headers: Record<string, string> = { ...(config.headers ?? {}) }
    config.headers = headers

    let body: BodyInit | undefined
    const data = config.data
    if (data !== undefined && data !== null && method !== 'GET' && method !== 'HEAD') {
      if (typeof FormData !== 'undefined' && data instanceof FormData) {
        // boundary 必须由浏览器生成：手写 Content-Type 一律摘掉（axios 同口径）。
        for (const k of Object.keys(headers)) {
          if (k.toLowerCase() === 'content-type') delete headers[k]
        }
        body = data
      } else if (
        typeof data === 'string' ||
        data instanceof URLSearchParams ||
        data instanceof Blob ||
        data instanceof ArrayBuffer ||
        ArrayBuffer.isView(data)
      ) {
        body = data as BodyInit
      } else if (isPlainObject(data) || Array.isArray(data)) {
        body = JSON.stringify(data)
        if (!Object.keys(headers).some((k) => k.toLowerCase() === 'content-type')) {
          headers['Content-Type'] = 'application/json'
        }
      } else {
        body = String(data)
      }
    }

    const timeout = config.timeout ?? defaults.timeout ?? 0
    const controller = new AbortController()
    let timedOut = false
    let timer: ReturnType<typeof setTimeout> | undefined
    if (timeout > 0) {
      timer = setTimeout(() => {
        timedOut = true
        controller.abort()
      }, timeout)
    }
    const external = config.signal
    const onExternalAbort = () => controller.abort()
    if (external) {
      if (external.aborted) controller.abort()
      else external.addEventListener('abort', onExternalAbort, { once: true })
    }

    let res: Response
    try {
      res = await fetchFn(buildURL(config.baseURL, config.url ?? '', config.params), {
        method,
        headers,
        body,
        signal: controller.signal,
      })
    } catch (e) {
      if (timedOut) {
        throw new HttpError(`timeout of ${timeout}ms exceeded`, { code: 'ECONNABORTED', config })
      }
      if (external?.aborted || (e as { name?: string })?.name === 'AbortError') {
        throw new HttpError('canceled', { code: 'ERR_CANCELED', config, name: 'CanceledError' })
      }
      throw new HttpError('Network Error', { code: 'ERR_NETWORK', config })
    } finally {
      if (timer) clearTimeout(timer)
      if (external) external.removeEventListener('abort', onExternalAbort)
    }

    let responseData: unknown
    if (config.responseType === 'blob') {
      responseData = await res.blob()
    } else if (config.responseType === 'arraybuffer') {
      responseData = await res.arrayBuffer()
    } else {
      const text = await res.text()
      if (config.responseType === 'text' || text === '') {
        responseData = text
      } else {
        // axios 默认 transformResponse：能解析 JSON 就解析，失败保留原文。
        try {
          responseData = JSON.parse(text)
        } catch {
          responseData = text
        }
      }
    }

    const responseHeaders: Record<string, string> = {}
    res.headers.forEach((value, key) => {
      responseHeaders[key] = value
    })
    const response: HttpResponse = {
      data: responseData,
      status: res.status,
      statusText: res.statusText,
      headers: responseHeaders,
      config,
    }
    if (res.status < 200 || res.status >= 300) {
      throw new HttpError(`Request failed with status code ${res.status}`, {
        code: res.status >= 500 ? 'ERR_BAD_RESPONSE' : 'ERR_BAD_REQUEST',
        config,
        response,
      })
    }
    return response
  }

  async function request(rawConfig: HttpRequestConfig): Promise<any> {
    let config: HttpRequestConfig = {
      ...rawConfig,
      baseURL: rawConfig.baseURL ?? defaults.baseURL,
      timeout: rawConfig.timeout ?? defaults.timeout,
      headers: { ...(defaults.headers ?? {}), ...(rawConfig.headers ?? {}) },
    }
    // axios 口径：请求拦截器后加先跑，响应拦截器先加先跑。
    for (const interceptor of [...requestInterceptors].reverse()) {
      try {
        if (interceptor.onFulfilled) config = await interceptor.onFulfilled(config)
      } catch (e) {
        if (interceptor.onRejected) return interceptor.onRejected(e)
        throw e
      }
    }
    let promise: Promise<any> = dispatch(config)
    for (const interceptor of responseInterceptors) {
      promise = promise.then(
        interceptor.onFulfilled ?? undefined,
        interceptor.onRejected ?? undefined,
      )
    }
    return promise
  }

  const client = ((config: HttpRequestConfig) => request(config)) as HttpClient
  client.get = (url: string, config?: HttpRequestConfig) => request({ ...config, method: 'get', url })
  client.delete = (url: string, config?: HttpRequestConfig) => request({ ...config, method: 'delete', url })
  client.post = (url: string, data?: unknown, config?: HttpRequestConfig) =>
    request({ ...config, method: 'post', url, data })
  client.put = (url: string, data?: unknown, config?: HttpRequestConfig) =>
    request({ ...config, method: 'put', url, data })
  client.patch = (url: string, data?: unknown, config?: HttpRequestConfig) =>
    request({ ...config, method: 'patch', url, data })
  client.interceptors = {
    request: {
      use: (onFulfilled, onRejected) => {
        requestInterceptors.push({ onFulfilled, onRejected })
      },
    },
    response: {
      use: (onFulfilled, onRejected) => {
        responseInterceptors.push({ onFulfilled, onRejected })
      },
    },
  }
  return client
}

/** 裸客户端（无拦截器）：对齐原裸 axios.get/post 的 {data} 返回形。 */
export const http = createHttpClient()
