// economy.ts 单测用的 api/index 替身：把 '@/api'（./index）的默认导出换成可注入
// 的 handler，避免测试去加载整个 http 客户端 + auth 拦截器。
export const fakeApi = {
  handler: async () => ({}),
}

const fakeApiProxy = {
  get: (...args) => fakeApi.handler('GET', ...args),
  post: (...args) => fakeApi.handler('POST', ...args),
  put: (...args) => fakeApi.handler('PUT', ...args),
  patch: (...args) => fakeApi.handler('PATCH', ...args),
  delete: (...args) => fakeApi.handler('DELETE', ...args),
}

export default fakeApiProxy
