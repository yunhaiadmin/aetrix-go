package biz

import "github.com/yunhaiadmin/aetrix-go/internal/biz/webauthn"

// base64url 工具（py_webauthn 口径：无填充、解码对非字母表字符宽容）。
// 实现随 WebAuthn 校验一起在 internal/biz/webauthn——biz 的 Passkey
// challenge token 签发/校验也用同一口径，故在这里留同义封装。
func b64urlEncode(raw []byte) string { return webauthn.Base64URLEncode(raw) }

func b64urlDecode(text string) ([]byte, error) { return webauthn.Base64URLDecode(text) }
