/**
 * 密码长度按 UTF-8 字节计（与后端一致；量测 §11-4）：
 * - 改密与找回两处新密码校验共用此口径，不许用 String.length（UTF-16
 *   码元数，中文/emoji 会少算）。
 * - 区间 8–64 字节，无复杂度要求；错误文案由调用方按量测写死
 *   「密码至少 8 字节」/「密码最多 64 字节」。
 */
export function passwordByteLength(password: string): number {
  return new TextEncoder().encode(password).length
}
