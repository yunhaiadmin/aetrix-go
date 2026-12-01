package webauth

import (
	"crypto/sha256"
	"encoding/hex"

	"golang.org/x/crypto/bcrypt"
)

// 密码口径对齐 security.py：新格式 $bcrypt-sha256$ 前缀 +
// bcrypt(sha256(密码).hexdigest() 的 ascii 字节)；旧 $2b$ 按密码
// UTF-8 前 72 字节校验；异常一律 False。

const BcryptSHA256Prefix = "$bcrypt-sha256$"

// DummyPasswordHash 对齐 security.DUMMY_PASSWORD_HASH：用户不
// 存在时照跑一次 verify 抹时序（常量原文照抄，不对应任何账号）。
const DummyPasswordHash = "$bcrypt-sha256$$2b$12$kPWrCX3Ll6lji7djM4hXTuTu9xf8sZgPxlieEjRIBnhsyN4Sfj9YO"

func bcryptInput(password string) []byte {
	sum := sha256.Sum256([]byte(password))
	return []byte(hex.EncodeToString(sum[:]))
}

// HashPassword 对齐 security.hash_password（gensalt 缺省 cost
// 12）。Go x/crypto 产 $2a$ 前缀、Python bcrypt 产 $2b$：两边
// checkpw/CompareHashAndPassword 互认，哈希串本身不入对拍字段。
func HashPassword(password string) (string, error) {
	digest, err := bcrypt.GenerateFromPassword(bcryptInput(password), 12)
	if err != nil {
		return "", err
	}
	return BcryptSHA256Prefix + string(digest), nil
}

// VerifyPassword 对齐 security.verify_password。
func VerifyPassword(plainPassword, hashedPassword string) bool {
	if hashedPassword == "" {
		return false
	}
	if len(hashedPassword) >= len(BcryptSHA256Prefix) &&
		hashedPassword[:len(BcryptSHA256Prefix)] == BcryptSHA256Prefix {
		err := bcrypt.CompareHashAndPassword(
			[]byte(hashedPassword[len(BcryptSHA256Prefix):]), bcryptInput(plainPassword))
		return err == nil
	}
	pw := []byte(plainPassword)
	if len(pw) > 72 {
		pw = pw[:72]
	}
	return bcrypt.CompareHashAndPassword([]byte(hashedPassword), pw) == nil
}

// NeedsRehash 对齐 security.needs_password_rehash：非空且非新
// 前缀 → True。
func NeedsRehash(hashedPassword string) bool {
	return hashedPassword != "" &&
		!(len(hashedPassword) >= len(BcryptSHA256Prefix) &&
			hashedPassword[:len(BcryptSHA256Prefix)] == BcryptSHA256Prefix)
}
