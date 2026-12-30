/** 人工客服深链：跳 Bot 客服系统（安全验证→选类型→描述落工单），与官网抽屉同口径。 */
export function supportBotUrl(botUsername: string): string {
  const name = botUsername.trim().replace(/^@/, '')
  return name ? `https://t.me/${name}?start=src_support` : ''
}
