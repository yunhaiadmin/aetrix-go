/**
 * 服信息（单服）
 *
 * 全站只有一个服。后台各页的作用域（套餐、订阅、媒体库、存储挂载、
 * 播放节点、Emby 服务入口）都取这唯一一个服，所以 store 保留：
 * 启动时拉一次服列表，各页从 realms[0] / activeId 取作用域。
 * 服的创建、切换等写操作已随单服收口下线，这里没有切换入口。
 */
import { defineStore } from 'pinia'
import { ref } from 'vue'
import { fetchRealms } from '@/api/admin'
import type { RealmRow, RealmSummary } from '@/types'

const LAST_REALM_KEY = 'admin_active_realm'

export const useRealmStore = defineStore('realm', () => {
  const realms = ref<RealmRow[]>([])
  const summary = ref<RealmSummary | null>(null)
  const activeId = ref<number | null>(null)
  const loading = ref(false)
  const loaded = ref(false)

  /** 当前服对象（列表还没加载时返回 null） */
  function activeRealm(): RealmRow | null {
    return realms.value.find((r) => r.id === activeId.value) || null
  }

  const activeName = () => activeRealm()?.name || ''

  /** 只取列表：Layout 启动时调用 */
  async function load(): Promise<void> {
    loading.value = true
    try {
      const data = await fetchRealms()
      realms.value = data.realms
      summary.value = data.summary
      activeId.value = data.active_realm_id
      try {
        localStorage.setItem(LAST_REALM_KEY, String(data.active_realm_id))
      } catch {
        /* 隐私模式等场景忽略 */
      }
      loaded.value = true
    } finally {
      loading.value = false
    }
  }

  /** 重新拉取（节点体检等改动后调用） */
  async function refresh(): Promise<void> {
    const data = await fetchRealms()
    realms.value = data.realms
    summary.value = data.summary
    activeId.value = data.active_realm_id
  }

  return { realms, summary, activeId, loading, loaded, activeRealm, activeName, load, refresh }
})
