// Package fernet 是 Fernet 对称加密格式的最小 Go 实现（与 Python
// cryptography.fernet 互通），只服务 mount_source_credentials 的
// 双格式密封兼容层（E6）：格式细节在仓库 Python 侧不可见（属
// cryptography 库内部），本实现按 Fernet 公开规范落地，并由对拍
// 夹具用 Python cryptography 生成的真实样本钉死互通性。
//
// 格式：token = urlsafe_b64(
//
//	0x80 ‖ uint64be(unix 时间戳) ‖ 16B IV ‖
//	AES-128-CBC(加密密钥, IV, PKCS7(明文)) ‖
//	HMAC-SHA256(签名密钥, 以上全部))
//
// 32B 密钥前 16B 为签名密钥、后 16B 为加密密钥。
package fernet

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

// KeyFromBase64 把 urlsafe-base64 的 32B 密钥文本解成密钥字节
// （对应 Fernet(key) 构造时的内部解码；兼容带/不带填充）。
func KeyFromBase64(text string) ([]byte, error) {
	for _, enc := range []*base64.Encoding{
		base64.URLEncoding, base64.RawURLEncoding,
	} {
		if key, err := enc.DecodeString(text); err == nil {
			if len(key) != 32 {
				return nil, fmt.Errorf("fernet: key must be 32 bytes, got %d", len(key))
			}
			return key, nil
		}
	}
	return nil, errors.New("fernet: key is not valid urlsafe base64")
}

// Encrypt 用 32B 密钥密封明文，产出 urlsafe-base64 token 文本
// （带填充，与 cryptography 的输出同形）。
func Encrypt(key, plaintext []byte) (string, error) {
	if len(key) != 32 {
		return "", fmt.Errorf("fernet: key must be 32 bytes, got %d", len(key))
	}
	iv := make([]byte, 16)
	if _, err := rand.Read(iv); err != nil {
		return "", err
	}
	return encryptAt(key, plaintext, iv, time.Now().Unix())
}

// encryptAt 是带固定 IV/时间戳的密封（供单测与对拍钉死字节布局）。
func encryptAt(key, plaintext, iv []byte, ts int64) (string, error) {
	signingKey, encryptionKey := key[:16], key[16:]
	block, err := aes.NewCipher(encryptionKey)
	if err != nil {
		return "", err
	}
	padded := pkcs7Pad(plaintext, aes.BlockSize)
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)

	body := make([]byte, 0, 1+8+16+len(ciphertext)+32)
	body = append(body, 0x80)
	var tsb [8]byte
	binary.BigEndian.PutUint64(tsb[:], uint64(ts))
	body = append(body, tsb[:]...)
	body = append(body, iv...)
	body = append(body, ciphertext...)
	mac := hmac.New(sha256.New, signingKey)
	mac.Write(body)
	body = append(body, mac.Sum(nil)...)
	return base64.URLEncoding.EncodeToString(body), nil
}

// Decrypt 解开 token 文本（对应 Fernet.decrypt，无 TTL 口径：不做
// 时间窗校验，与 Python 侧 unseal 的调用方式一致）。任何格式/签名
// 不符回 error，绝不返回部分明文。
func Decrypt(key []byte, token string) ([]byte, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("fernet: key must be 32 bytes, got %d", len(key))
	}
	var raw []byte
	var err error
	for _, enc := range []*base64.Encoding{
		base64.URLEncoding, base64.RawURLEncoding,
	} {
		if raw, err = enc.DecodeString(token); err == nil {
			break
		}
	}
	if err != nil {
		return nil, errors.New("fernet: token is not valid base64")
	}
	// 最小长度：版本 1 + 时间戳 8 + IV 16 + 至少一块密文 16 + HMAC 32。
	if len(raw) < 1+8+16+16+32 {
		return nil, errors.New("fernet: token too short")
	}
	if raw[0] != 0x80 {
		return nil, errors.New("fernet: unsupported token version")
	}
	signingKey, encryptionKey := key[:16], key[16:]
	body, sig := raw[:len(raw)-32], raw[len(raw)-32:]
	mac := hmac.New(sha256.New, signingKey)
	mac.Write(body)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return nil, errors.New("fernet: signature mismatch")
	}
	iv := raw[9:25]
	ciphertext := raw[25 : len(raw)-32]
	if len(ciphertext)%aes.BlockSize != 0 {
		return nil, errors.New("fernet: ciphertext not block aligned")
	}
	block, err := aes.NewCipher(encryptionKey)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ciphertext)
	return pkcs7Unpad(plain, aes.BlockSize)
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	n := blockSize - len(data)%blockSize
	out := make([]byte, len(data)+n)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(n)
	}
	return out
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("fernet: bad padded length")
	}
	n := int(data[len(data)-1])
	if n == 0 || n > blockSize || n > len(data) {
		return nil, errors.New("fernet: bad padding")
	}
	for i := len(data) - n; i < len(data); i++ {
		if int(data[i]) != n {
			return nil, errors.New("fernet: bad padding")
		}
	}
	return data[:len(data)-n], nil
}
