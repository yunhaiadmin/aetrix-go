package readapi

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

// 本文件对齐 backend/security.py 的密码校验（第 5 步 S6 收敛：
// Go 侧唯一实现，协议面登录与后续门户面共用，不另立第二套）。

// bcryptSHA256Prefix 是新格式哈希的前缀（security._BCRYPT_SHA256_PREFIX）。
const bcryptSHA256Prefix = "$bcrypt-sha256$"

// DummyPasswordHash 对齐 security.DUMMY_PASSWORD_HASH：用户不存在时
// 也走一次等价 bcrypt 校验抹平时序差（防用户名枚举）。本常量由
// hash_password 对随机口令预生成，不对应任何真实账号。
const DummyPasswordHash = "$bcrypt-sha256$$2b$12$kPWrCX3Ll6lji7djM4hXTuTu9xf8sZgPxlieEjRIBnhsyN4Sfj9YO"

// bcryptInput 对齐 security._bcrypt_input：sha256(明文 UTF-8) 的
// hex 摘要（ascii 字节），把任意长度密码压到固定长度再交给 bcrypt。
func bcryptInput(plain string) []byte {
	sum := sha256.Sum256([]byte(plain))
	return []byte(hex.EncodeToString(sum[:]))
}

// VerifyPassword 对齐 security.verify_password：
//   - 哈希为空 → false；
//   - 哈希含非 ASCII → false（Python encode("ascii") 抛
//     UnicodeEncodeError，被捕获回 False）；
//   - "$bcrypt-sha256$" 前缀 → bcrypt 校验对象是 sha256 hex 摘要；
//   - 旧式 → 明文 UTF-8 的前 72 字节（Python 显式截断，可能切开
//     多字节字符，按字节截断同口径）；
//   - bcrypt 的一切错误（格式非法、cost 越界等）→ false。
//
// Python 对非 str 类型的 plain 会抛 AttributeError 且不捕获（登录
// 面表现为 500）——Go 签名只收 string，该口径由调用方在进本函数
// 之前处理（见 proto 的登录 handler）。
func VerifyPassword(plain, hashed string) bool {
	if hashed == "" {
		return false
	}
	if strings.ContainsFunc(hashed, func(r rune) bool { return r > 0x7f }) {
		return false
	}
	if strings.HasPrefix(hashed, bcryptSHA256Prefix) {
		err := bcrypt.CompareHashAndPassword(
			[]byte(hashed[len(bcryptSHA256Prefix):]), bcryptInput(plain))
		return err == nil
	}
	raw := []byte(plain)
	if len(raw) > 72 {
		raw = raw[:72]
	}
	return bcrypt.CompareHashAndPassword([]byte(hashed), raw) == nil
}

// NeedsPasswordRehash 对齐 security.needs_password_rehash：非空且
// 不是新格式前缀 = 仍是旧 bcrypt 格式，可在成功登录时升级。
func NeedsPasswordRehash(hashed string) bool {
	return hashed != "" && !strings.HasPrefix(hashed, bcryptSHA256Prefix)
}
