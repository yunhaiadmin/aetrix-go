package fernet

import (
	"bytes"
	"encoding/base64"
	"testing"
)

// pythonVector 是 Python cryptography.fernet 用密钥
// base64.urlsafe_b64encode(sha256("s0-parity-secret")) 密封
// "hello-凭据-123" 的真实样本（2026-11-30 生成），钉死跨实现互通。
const pythonVectorKey = "v7YDy4TB7L0dNUGZYjWoVS8vUa0UXfUOo-OKw8UU5Qg="
const pythonVectorToken = "gAAAAABrDRuuMXDfptQbLM5X1Zz5W40d-d7FeqsoxPqmOk3ZRx7ZZnHtMkWngPMuv7qKYb6EUhoLwPQCdEIWYTCUYMs3Rxr6mRRntCss3HCv-TDYBMq2uxM="

func TestDecryptPythonVector(t *testing.T) {
	key, err := KeyFromBase64(pythonVectorKey)
	if err != nil {
		t.Fatalf("KeyFromBase64: %v", err)
	}
	plain, err := Decrypt(key, pythonVectorToken)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if string(plain) != "hello-凭据-123" {
		t.Fatalf("plaintext = %q", plain)
	}
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	for _, msg := range []string{"", "a", "0123456789abcdef", "longer-than-one-block-message!!"} {
		tok, err := Encrypt(key, []byte(msg))
		if err != nil {
			t.Fatalf("Encrypt: %v", err)
		}
		plain, err := Decrypt(key, tok)
		if err != nil {
			t.Fatalf("Decrypt: %v", err)
		}
		if !bytes.Equal(plain, []byte(msg)) {
			t.Fatalf("round trip = %q, want %q", plain, msg)
		}
	}
}

func TestDecryptRejectsTamper(t *testing.T) {
	key, err := KeyFromBase64(pythonVectorKey)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.URLEncoding.DecodeString(pythonVectorToken)
	raw[len(raw)-40] ^= 0x01 // 改一字节密文
	tampered := base64.URLEncoding.EncodeToString(raw)
	if _, err := Decrypt(key, tampered); err == nil {
		t.Fatal("tampered token decrypted without error")
	}
	otherKey := make([]byte, 32)
	if _, err := Decrypt(otherKey, pythonVectorToken); err == nil {
		t.Fatal("token decrypted with wrong key")
	}
	if _, err := Decrypt(key, "not-a-token"); err == nil {
		t.Fatal("garbage token decrypted without error")
	}
}

func TestKeyFromBase64RejectsBadLength(t *testing.T) {
	short := base64.URLEncoding.EncodeToString([]byte("0123456789abcdef"))
	if _, err := KeyFromBase64(short); err == nil {
		t.Fatal("16-byte key accepted")
	}
}
