import { computed, ref, type ComputedRef, type Ref } from 'vue'

export interface UseListPageOptions {
  /** 每页条数（默认 20） */
  pageSize?: number
  /** 拉取当前页数据：页码 / offset 已更新后调用；错误处理留在页面自己的 load 内 */
  load: () => void | Promise<unknown>
  /**
   * 每次翻页或回到第 1 页、发请求之前的钩子。
   * 用于与被分页驱动的附属状态同步（例如清空表格勾选）。
   */
  beforeLoad?: () => void
}

export interface ListPage {
  /** 当前页（1-based，与 el-pagination 口径一致） */
  page: Ref<number>
  /** 总条数：接口返回后由页面的 load 写入 */
  total: Ref<number>
  /** 当前偏移量 `(page - 1) * pageSize`，偏移式分页接口直接取用 */
  offset: ComputedRef<number>
  /** 总页数（至少 1） */
  pageCount: ComputedRef<number>
  /** 翻页（DataTable `@page-change` / el-pagination `@current-change`） */
  onPageChange: (page: number) => void
  /** 回到第 1 页并重新加载（筛选变化 / 查询 / 重置） */
  loadFromStart: () => void
}

/**
 * 管理端列表页分页样板收口（2026-12-26）。
 *
 * 收掉各页重复的 `page`/`total`/`offset`/`pageNum` 状态与
 * `onPageChange`（翻页）、`loadFromStart`（回第一页再拉）三件套；
 * 兼容两种既有接口口径：
 * - 偏移式（limit/offset 入参）：用 `offset.value`，`page` 用来喂 `:pagination`；
 * - 页码式（page 从 1 起）：用 `page.value` 换算 offset 或直接传页码。
 *
 * 渲染 / 加载结果仍由页面自己的 `load()` 负责（请求序号、空页回退、错误态各不相同，
 * 不强行收进这里）；本 composable 只管分页状态与切换时序。
 */
export function useListPage(options: UseListPageOptions): ListPage {
  const pageSize = options.pageSize ?? 20
  const page = ref(1)
  const total = ref(0)
  const offset = computed(() => (page.value - 1) * pageSize)
  const pageCount = computed(() => Math.max(1, Math.ceil(total.value / pageSize)))

  function applyPage(next: number) {
    // 页码来自组件事件（1-based 整数）；防御非法值，落到第 1 页
    page.value = Math.max(1, Math.floor(next) || 1)
  }

  function onPageChange(next: number) {
    options.beforeLoad?.()
    applyPage(next)
    void options.load()
  }

  function loadFromStart() {
    options.beforeLoad?.()
    page.value = 1
    void options.load()
  }

  return { page, total, offset, pageCount, onPageChange, loadFromStart }
}
