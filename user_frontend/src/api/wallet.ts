/**
 * 钱包余额 API（用户端 /api/user/wallet*，钱包批 1 建、批 2 接扣款）。
 *
 * 金额一律字符串（两位小数），不在前端做 float 运算；余额不足等
 * 业务拒绝走后端 detail 文案直接展示。
 */
import api from '@/api'

export interface WalletLedgerRow {
  id: number
  user_id: number
  kind: string
  amount: string
  balance_after: string
  ref_id: string | null
  note: string | null
  operator_id: number | null
  created_at: string | null
}

export interface WalletInfo {
  balance: string
  wallet_enabled: boolean
  ledger: WalletLedgerRow[]
  ledger_total: number
  /** 在线充值信息（钱包批 3）：后端未下发时为 undefined（旧后端兼容） */
  topup?: WalletTopupInfo
}

/**
 * 在线充值信息（口径对应友站 pay/info，随钱包信息接口下发）：
 * usd2cny 是含缓冲的生效汇率（字符串防 float）；fee_rate 是全局默认
 * 手续费率 %（旧字段，保留兼容）；fee_rates 是按支付方式（payment_method
 * 取值）的百分比数字（如 alipay: 5、wxpay: 5.5、数字货币 0）；
 * fee_bps 是同一套费率的整数基点（1bp = 0.01%，金额精确预算用）。
 * min/max 是单笔限额（美元串给展示、美分给校验，max_usd_fen=0 为不限）；
 * 前端金额校验与提示全按本块走，不写死。
 */
export interface WalletTopupInfo {
  enabled: boolean
  usd2cny: string | null
  fee_rate: number
  /** 按支付方式的手续费率（%）：如 { alipay: 5, wxpay: 5.5, usdt.tron: 0 } */
  fee_rates?: Record<string, number>
  /** 按支付方式的整数基点（1bp = 0.01%）：如 { alipay: 500, wxpay: 550 } */
  fee_bps?: Record<string, number>
  /** 充值赠金生效百分比（活动期外/关闭为 0，前端据此显隐标识） */
  bonus_pct?: number
  /** 赠金展示文案（{pct} 占位替换为生效百分比；空＝默认文案） */
  bonus_label?: string
  min_usd_fen: number
  max_usd_fen: number
  min_usd: string
  max_usd_epay: string | null
  methods: string[]
  /** 数字货币收款选项（管理员启用的「资产.网络」列表，后端
   * 配置齐备才下发；缺省/空数组＝不显示数字货币页签） */
  crypto_options?: CryptoPayOption[]
}

/** 数字货币收款选项：type 即下单 payment_method（资产.网络） */
export interface CryptoPayOption {
  type: string
  asset: string
  network: string
}

export interface WalletTopupCreateResult {
  ok: boolean
  order_no: string
  amount_usd: string
  amount_usd_fen: number
  amount_cny: string
  amount_cny_fen: number
  credit_usd: string
  bonus_pct?: number
  bonus_usd?: string
  bonus_usd_fen?: number
  rate: string
  fee_pct: number
  /** 本项目本次订单的手续费精确基点（1bp = 0.01%） */
  fee_bp?: number
  pay_url: string
  message: string
}

export interface WalletTopupOrder {
  ok: boolean
  order_no: string
  status: 'pending' | 'paid' | 'failed' | 'expired'
  amount_usd: string
  amount_usd_fen: number
  amount_cny: string
  amount_cny_fen: number
  credit_usd: string
  credit_usd_fen: number
  bonus_pct?: number
  bonus_usd?: string
  bonus_usd_fen?: number
  payment_method: string
  paid_at: string | null
  created_at: string | null
}

export interface WalletLedgerPage {
  items: WalletLedgerRow[]
  total: number
  page: number
  page_size: number
}

export interface WalletPaySubscriptionResult {
  ok: boolean
  replayed: boolean
  order_id: string
  plan_name: string
  paid_amount: string
  list_price: string
  discount_amount: string
  balance_after: string
  subscription_id: number | null
  end_date: string | null
  /** 换套餐抵扣额与类型、购买月数（2026-11-14 按月重做后附带） */
  switch_credit?: string
  switch_type?: string
  months?: number
}

/** 流水 kind 的人话文案（未知 kind 原样显示，不造假文案） */
export function walletKindText(kind: string): string {
  const map: Record<string, string> = {
    recharge: '在线充值',
    topup_bonus: '充值赠金',
    admin_adjust: '管理员调整',
    gift_code: '兑换码入账',
    gift_code_refund: '礼品卡过期退款',
    rebate: '邀请返利',
    subscription_purchase: '购买订阅',
    traffic_purchase: '购买流量',
    refund: '订单退款',
    rebate_reversal: '返利撤回',
    pool_reward: '贡献池激励',
  }
  return map[kind] ?? kind
}

/** 一行流水的展示标签：gift_code 正负两用（生成扣款 / 兑换入账），按符号分 */
export function walletLedgerLabel(row: WalletLedgerRow): string {
  if (row.kind === 'gift_code' && Number(row.amount) < 0) return '生成礼品卡'
  return walletKindText(row.kind)
}

export interface GiftCodeItem {
  id: number
  code: string
  amount: string
  status: 'unused' | 'used' | 'expired'
  created_at: string | null
  expires_at: string | null
}

export interface GiftCodeCreateResult {
  ok: boolean
  code: string
  amount: string
  valid_days: number
  expires_at: string
  balance: string
}

export const walletApi = {
  /** 余额 + 最近流水（第一页）：失败抛错，由调用方决定是否隐藏入口 */
  get: () => api.get<never, WalletInfo>('/api/user/wallet'),
  /** 流水分页（可按 kind 筛选） */
  ledger: (params?: { kind?: string; page?: number; page_size?: number }) =>
    api.get<never, WalletLedgerPage>('/api/user/wallet/ledger', { params }),
  /** 余额买订阅：idempotencyKey 由调用方每次确认生成一个新键；
   * months 为购买月数（1–12，缺省＝套餐基准月数） */
  paySubscription: (data: {
    plan_id: number
    months?: number
    coupon_code?: string
    line_category?: string
    idempotency_key: string
  }) =>
    api.post<never, WalletPaySubscriptionResult>(
      '/api/user/wallet/pay-subscription',
      data,
    ),
  /** 余额兑换码入账 */
  redeem: (code: string) =>
    api.post<never, { ok: boolean; message?: string; balance_value?: string; balance?: string }>(
      '/api/user/wallet/redeem',
      { code },
    ),
  /** 把余额做成礼品卡：amount 为金额字符串（两位小数），valid_days 1–7 */
  createGiftCode: (data: { amount: string; valid_days: number }) =>
    api.post<never, GiftCodeCreateResult>('/api/user/wallet/gift-codes', data),
  /** 我生成的礼品卡列表（status：all / unused / used / expired） */
  giftCodes: (status: 'all' | 'unused' | 'used' | 'expired' = 'all') =>
    api.get<never, { items: GiftCodeItem[]; total: number }>(
      '/api/user/wallet/gift-codes',
      { params: { status } },
    ),
  /** 在线充值下单：amount_usd 为美元金额字符串（两位小数），返回支付跳转地址 */
  createTopupOrder: (data: { amount_usd: string; payment_method: string }) =>
    api.post<never, WalletTopupCreateResult>(
      '/api/user/wallet/topup/orders',
      data,
    ),
  /** 查询本人充值单状态（等待屏轮询到账用，只读；非本人/不存在 404） */
  getTopupOrder: (orderNo: string) =>
    api.get<never, WalletTopupOrder>(
      `/api/user/wallet/topup/orders/${encodeURIComponent(orderNo)}`,
    ),
}

/** 每次确认生成一个新幂等键（与 TrafficPurchaseModal 同一写法） */
export function newWalletKey(): string {
  try {
    return crypto.randomUUID()
  } catch {
    return `w-${Date.now()}-${Math.random().toString(36).slice(2, 10)}`
  }
}
