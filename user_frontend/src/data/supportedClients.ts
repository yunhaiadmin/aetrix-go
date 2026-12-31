/**
 * 支持的客户端 · 单一数据源（2026-12-31）
 *
 * 用户端「新人指南」（src/views/game/NewbieGuideView.vue）是唯一展示处，
 * 界面统一由 src/components/panel/SupportedClientsPanel.vue 渲染；
 * 原「客户端」独立页 /server 已删除（旧地址重定向到 /game/guide）。
 *
 * 纪律：
 * - 13 款客户端、分类、免费/付费、平台、特点与官方入口只在这里维护；
 * - 所有外链必须是 https，且只指向各客户端官方渠道（App Store / Google Play /
 *   GitHub / 微软商店 / 官网 / 官方 Telegram 发布频道）；
 * - 不写任何线路地址字样：服务器地址只由后端按资格下发（见 api/guide.ts），
 *   配置步骤里只用通用占位符示例，并提醒以「Emby 线路」弹窗实际显示为准。
 */

export type ClientPlatform = 'apple' | 'android' | 'tv' | 'windows'
export type ClientGroupKey = ClientPlatform | 'cross'
export type ClientTabKey = 'all' | ClientPlatform
export type ClientPrice = 'free' | 'paid'
export type ClientLinkKind =
  | 'appstore'
  | 'googleplay'
  | 'github'
  | 'microsoft'
  | 'official'
  | 'telegram'

export interface ClientLink {
  kind: ClientLinkKind
  /** 按钮文字（去下载 / App Store / Google Play / GitHub / 微软商店 / Telegram / 官网） */
  label: string
  url: string
}

export interface SupportedClient {
  id: string
  name: string
  price: ClientPrice
  /** 「全部」页里的归属分组（决定出现位置；跨平台单列一组，平台页签按 platforms 筛选） */
  group: ClientGroupKey
  /** 归属的平台页签（跨平台客户端填多个，保证在 Apple / Android / TV 下都能看到） */
  platforms: ClientPlatform[]
  /** 支持设备的人话说明 */
  platformLabel: string
  /** 1–2 条简短特点（Aetrix 自己的口吻） */
  highlights: string[]
  /** 需要额外提醒的一句话（如地区限制） */
  note?: string
  links: ClientLink[]
}

export interface ClientTab {
  key: ClientTabKey
  label: string
}

export interface ClientGroup {
  key: ClientGroupKey
  label: string
}

export const CLIENT_TABS: ClientTab[] = [
  { key: 'all', label: '全部' },
  { key: 'apple', label: 'Apple' },
  { key: 'android', label: 'Android' },
  { key: 'tv', label: 'TV' },
  { key: 'windows', label: 'Windows' },
]

export const CLIENT_GROUPS: ClientGroup[] = [
  { key: 'apple', label: 'Apple 生态' },
  { key: 'android', label: 'Android 手机 / 平板' },
  { key: 'tv', label: 'Android TV / Google TV' },
  { key: 'windows', label: 'Windows / PC' },
  { key: 'cross', label: '跨平台（苹果、安卓都能装）' },
]

export const SUPPORTED_CLIENTS: SupportedClient[] = [
  /* ---------- Apple 生态 ---------- */
  {
    id: 'lenna',
    name: 'Lenna',
    price: 'free',
    group: 'apple',
    platforms: ['apple'],
    platformLabel: 'iPhone / iPad / Apple TV / Mac（Apple Silicon）',
    highlights: ['免费使用，上手轻量', '苹果全家桶一台设备都不落'],
    note: '仅海外区 App Store 上架',
    links: [
      {
        kind: 'appstore',
        label: 'App Store',
        url: 'https://apps.apple.com/us/app/lenna-%E5%AA%92%E4%BD%93%E5%BA%93%E6%92%AD%E6%94%BE%E5%99%A8/id6502967807?l=zh-Hans-CN',
      },
    ],
  },
  {
    id: 'infuse',
    name: 'Infuse',
    price: 'paid',
    group: 'apple',
    platforms: ['apple'],
    platformLabel: 'iPhone / iPad / Apple TV / Mac / Vision Pro',
    highlights: ['苹果生态最成熟、兼容性极强', '全系苹果设备都支持，包括 Vision Pro'],
    links: [{ kind: 'official', label: '官网', url: 'https://firecore.com/infuse' }],
  },
  {
    id: 'forward',
    name: 'Forward',
    price: 'paid',
    group: 'apple',
    platforms: ['apple'],
    platformLabel: 'iPhone / iPad / Apple TV / Mac',
    highlights: ['新一代苹果生态媒体客户端', '功能丰富，完成度高'],
    links: [
      {
        kind: 'appstore',
        label: 'App Store',
        url: 'https://apps.apple.com/cn/app/forward-%E6%96%B0%E8%A7%86%E7%95%8C/id6503940939',
      },
    ],
  },
  {
    id: 'senplayer',
    name: 'SenPlayer',
    price: 'paid',
    group: 'apple',
    platforms: ['apple'],
    platformLabel: 'iPhone / iPad / Apple TV / Mac',
    highlights: ['偏纯粹的播放器路线', '本地与服务器片源兼容性好'],
    links: [
      {
        kind: 'appstore',
        label: 'App Store',
        url: 'https://apps.apple.com/cn/app/senplayer-%E5%85%A8%E8%83%BD%E8%A7%86%E9%A2%91%E6%92%AD%E6%94%BE%E5%99%A8-%E7%BD%91%E7%9B%98%E7%9B%B4%E8%BF%9E/id6443975850',
      },
    ],
  },

  /* ---------- Android 手机 / 平板 ---------- */
  {
    id: 'yamby',
    name: 'Yamby',
    price: 'free',
    group: 'android',
    platforms: ['android', 'tv'],
    platformLabel: 'Android / Android TV',
    highlights: ['安卓端口碑好，免费好用', '电视端建议下载 32 位版本'],
    links: [
      {
        kind: 'googleplay',
        label: 'Google Play',
        url: 'https://play.google.com/store/apps/details?id=com.hush.yamby&hl=zh',
      },
      { kind: 'telegram', label: 'Telegram', url: 'https://t.me/yamby_release' },
    ],
  },
  {
    id: 'afusekt',
    name: 'AfuseKt',
    price: 'paid',
    group: 'android',
    platforms: ['android', 'tv'],
    platformLabel: 'Android / Android TV',
    highlights: ['手机与电视同步体验好', '手机、平板、电视都能装'],
    links: [
      { kind: 'github', label: 'GitHub', url: 'https://github.com/AttemptD/AfuseKt-release' },
      { kind: 'telegram', label: 'Telegram', url: 'https://t.me/AfusektAndroid' },
    ],
  },
  {
    id: 'hills',
    name: 'Hills',
    price: 'paid',
    group: 'android',
    platforms: ['android'],
    platformLabel: 'Android',
    highlights: ['功能全面', '支持跨服聚合搜索'],
    links: [
      {
        kind: 'googleplay',
        label: 'Google Play',
        url: 'https://play.google.com/store/apps/details?id=com.mountains.hills&hl=zh',
      },
    ],
  },

  /* ---------- Android TV / Google TV ---------- */
  {
    id: 'flow',
    name: 'Flow',
    price: 'paid',
    group: 'tv',
    platforms: ['tv'],
    platformLabel: 'Android TV / Google TV',
    highlights: ['专为电视大屏与遥控器优化', '大屏观影操作顺手'],
    links: [{ kind: 'github', label: 'GitHub', url: 'https://github.com/Flow-Media-Client/Flow-release' }],
  },
  {
    id: 'tvxemby',
    name: 'TVxEmby',
    price: 'free',
    group: 'tv',
    platforms: ['tv'],
    platformLabel: 'Android TV / Google TV',
    highlights: ['免费电视客户端', '适合盒子用户'],
    links: [{ kind: 'telegram', label: 'Telegram', url: 'https://t.me/tvxemby' }],
  },

  /* ---------- Windows / PC ---------- */
  {
    id: 'hills-lite',
    name: 'Hills Lite',
    price: 'paid',
    group: 'windows',
    platforms: ['windows'],
    platformLabel: 'Windows',
    highlights: ['简洁灵活', 'Windows 桌面轻量之选'],
    links: [
      { kind: 'microsoft', label: '微软商店', url: 'https://apps.microsoft.com/detail/9nxnzfrllwzx?hl=zh-cn' },
    ],
  },
  {
    id: 'xiaohuan',
    name: '小幻影视',
    price: 'paid',
    group: 'windows',
    platforms: ['windows'],
    platformLabel: 'Windows',
    highlights: ['界面美观', '支持多种媒体源'],
    links: [
      { kind: 'microsoft', label: '微软商店', url: 'https://apps.microsoft.com/detail/9nb0h051m4v4?hl=zh-CN' },
    ],
  },

  /* ---------- 跨平台 ---------- */
  {
    id: 'vidhub',
    name: 'VidHub',
    price: 'paid',
    group: 'cross',
    platforms: ['apple', 'android', 'tv'],
    platformLabel: 'iPhone / iPad / Apple TV / Mac / Android / Android TV',
    highlights: ['简洁易上手', '苹果、安卓双生态通吃'],
    links: [{ kind: 'official', label: '官网', url: 'https://zh.okaapps.com/product/1659622164' }],
  },
  {
    id: 'capyplayer',
    name: '卡皮巴拉 CapyPlayer',
    price: 'paid',
    group: 'cross',
    platforms: ['apple', 'android'],
    platformLabel: 'Android / iPhone / iPad',
    highlights: ['轻量好上手', '手机、平板都能装'],
    links: [{ kind: 'official', label: '官网', url: 'https://capyplayer.feifeiduck.com/zh' }],
  },
]

/** 页签筛选：全部原样返回，其余按 platforms 命中（跨平台客户端会在多个页签出现） */
export function clientsForTab(
  clients: SupportedClient[],
  tab: ClientTabKey,
): SupportedClient[] {
  if (tab === 'all') return clients.slice()
  return clients.filter((c) => c.platforms.includes(tab))
}

export interface ClientGroupSlice {
  key: string
  label: string
  clients: SupportedClient[]
}

/**
 * 视图分组：
 * - 「全部」按 CLIENT_GROUPS 顺序分五组（苹果 / 安卓 / TV / Windows / 跨平台）；
 * - 平台页签只返回一组（label 为空，界面不重复画组标题），组内跨平台客户端排后面。
 */
export function groupClientsForTab(
  clients: SupportedClient[],
  tab: ClientTabKey,
): ClientGroupSlice[] {
  if (tab === 'all') {
    return CLIENT_GROUPS.map((g) => ({
      key: g.key,
      label: g.label,
      clients: clients.filter((c) => c.group === g.key),
    })).filter((g) => g.clients.length > 0)
  }
  const inTab = clientsForTab(clients, tab)
  const primary = inTab.filter((c) => c.group === tab)
  const rest = inTab.filter((c) => c.group !== tab)
  return [{ key: tab, label: '', clients: [...primary, ...rest] }]
}

/* ============================================================
   配置步骤（「Emby 线路」弹窗的「配置教程」入口也跳到这里）
   ============================================================ */

export interface SetupField {
  key: string
  label: string
  /** 填写内容（通用占位，不写真实线路地址） */
  value: string
  hint: string
  /** 值按等宽代码样式展示 */
  mono?: boolean
}

export const CLIENT_SETUP_STEPS: string[] = [
  '开通有效订阅后，进入「我的 → 服务器地址」，打开「Emby 线路」弹窗，复制里面显示的线路地址。不同套餐或线路地址可能不同，以弹窗实际显示的为准。',
  '打开装好的客户端，选择「添加服务器」，按下面的表格填好 5 项信息。',
  '登录成功后片库就会出来，挑一部直接看即可。',
]

export const CLIENT_SETUP_FIELDS: SetupField[] = [
  {
    key: 'protocol',
    label: '协议',
    value: 'https',
    hint: '推荐使用加密连接',
    mono: true,
  },
  {
    key: 'host',
    label: '服务器地址',
    value: '粘贴刚复制的线路地址',
    hint: '不要带多余空格；有的客户端只填纯域名，有的要填带 https:// 的完整地址',
  },
  {
    key: 'port',
    label: '端口',
    value: '443',
    hint: '没有特别标注端口的线路，都用 HTTPS 443',
    mono: true,
  },
  {
    key: 'username',
    label: '用户名',
    value: '你的 Aetrix 账号用户名',
    hint: '与网站登录账号相同',
  },
  {
    key: 'password',
    label: '密码',
    value: '你的 Aetrix 账号密码',
    hint: '与网站登录密码相同',
  },
]

/** 格式示意：占位符写法，绝不写真实线路域名；实际以「Emby 线路」弹窗显示为准 */
export const CLIENT_SETUP_EXAMPLE = {
  full: 'https://<你的线路地址>',
  split: { protocol: 'https', host: '<你的线路地址>', port: '443' },
  note: '上面只是格式示意，实际地址请以「Emby 线路」弹窗里显示的为准。',
}

export const CLIENT_SETUP_TIPS: string[] = [
  '登录失败：先核对账号密码，再确认订阅还在有效期内。',
  '连不上：确认端口是 443，地址前后没有多余空格和斜杠。',
  '不确定用哪条线路：先到「线路测速」测一下，挑快的填。',
]

/** 全部客户端里用到的平台页签名（供单测核对覆盖度） */
export const CLIENT_PLATFORM_KEYS: ClientPlatform[] = ['apple', 'android', 'tv', 'windows']
