package mountcreds

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// Python 互通向量（cryptography.fernet 生成，2026-11-30）：
//   - fernet-v1：SECRET_KEY="s0-parity-secret" 密封 "hello-凭据-123"。
//   - kek-v1：KEK 密钥 BPVOG48W... 密封 {"kind":"drive_sa_ref"}。
const (
	pySecret     = "s0-parity-secret"
	pyFernetSeal = "fernet-v1:gAAAAABrDRuuMXDfptQbLM5X1Zz5W40d-d7FeqsoxPqmOk3ZRx7ZZnHtMkWngPMuv7qKYb6EUhoLwPQCdEIWYTCUYMs3Rxr6mRRntCss3HCv-TDYBMq2uxM="
	pyKEKKey     = "BPVOG48WWPz0jpuJE5AspSbVXXhkA1nvutqhKX3JYmQ="
	pyKEKSeal    = "kek-v1:gAAAAABrDRuukQ1AJ6_IU5sd6G9SKBJUut1S_iqYZmUgY3dW18Oa4BWQvbP9vXS99JyMljVzNFG6qGMQrWnh6_K3vpsPsZXTnt02_GXPLscl80F9JtTzkno="
)

func writeKEKFile(t *testing.T, dir, keyID, content string, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, keyID+".b64"), []byte(content+"\n"), perm); err != nil {
		t.Fatal(err)
	}
}

func TestUnsealPythonFernetVector(t *testing.T) {
	c := New(pySecret, "", nil)
	plain, err := c.UnsealCredentialRow(&CredentialRow{SealedCredential: pyFernetSeal, KeyID: "fernet-v1", Status: "active"})
	if err != nil {
		t.Fatalf("UnsealCredentialRow: %v", err)
	}
	if plain != "hello-凭据-123" {
		t.Fatalf("plain = %q", plain)
	}
}

func TestUnsealPythonKEKVector(t *testing.T) {
	dir := t.TempDir()
	writeKEKFile(t, dir, "main", pyKEKKey, 0o600)
	c := New(pySecret, dir, nil)
	plain, err := c.UnsealCredentialRow(&CredentialRow{SealedCredential: pyKEKSeal, KeyID: "main", Status: "active"})
	if err != nil {
		t.Fatalf("UnsealCredentialRow: %v", err)
	}
	if plain != `{"kind":"drive_sa_ref"}` {
		t.Fatalf("plain = %q", plain)
	}
}

func TestSealRoundTripBothFormats(t *testing.T) {
	dir := t.TempDir()
	writeKEKFile(t, dir, "k2026", pyKEKKey, 0o600)
	c := New(pySecret, dir, nil)

	sealed, keyID, err := c.SealSourceCredential("cookie-value", nil)
	if err != nil || keyID != "fernet-v1" {
		t.Fatalf("legacy seal: %q %q %v", sealed, keyID, err)
	}
	if plain, err := c.UnsealCredentialRow(&CredentialRow{SealedCredential: sealed, KeyID: keyID}); err != nil || plain != "cookie-value" {
		t.Fatalf("legacy unseal: %q %v", plain, err)
	}

	kid := "k2026"
	sealed, keyID, err = c.SealSourceCredential("cookie-value", &kid)
	if err != nil || keyID != "k2026" {
		t.Fatalf("kek seal: %q %q %v", sealed, keyID, err)
	}
	if plain, err := c.UnsealCredentialRow(&CredentialRow{SealedCredential: sealed, KeyID: keyID}); err != nil || plain != "cookie-value" {
		t.Fatalf("kek unseal: %q %v", plain, err)
	}
}

func TestUnsealRejectsUnknownAndBroken(t *testing.T) {
	c := New(pySecret, "", nil)
	for _, row := range []*CredentialRow{
		{SealedCredential: ""},
		{SealedCredential: "plain-no-prefix"},
		{SealedCredential: "v9:whatever"},
		{SealedCredential: "kek-v1:abc"},                   // kek 行缺 key_id
		{SealedCredential: "fernet-v1:not-a-real-token"},   // 坏信封
		{SealedCredential: pyKEKSeal, KeyID: ""},           // kek 向量但无 key_id
		{SealedCredential: pyKEKSeal, KeyID: "no-kek-dir"}, // KEK 目录未配
	} {
		if _, err := c.UnsealCredentialRow(row); err == nil {
			t.Fatalf("row %+v unsealed without error", row)
		} else {
			var se *SealedError
			var ke *KEKError
			if !errors.As(err, &se) && !errors.As(err, &ke) {
				t.Fatalf("row %+v: error type %T, want SealedError/KEKError", row, err)
			}
		}
	}
}

func TestKEKFileGuards(t *testing.T) {
	dir := t.TempDir()
	c := New(pySecret, dir, nil)
	// 权限非 0600 → 拒。
	writeKEKFile(t, dir, "loose", pyKEKKey, 0o644)
	if _, err := c.SealWithKEK("x", "loose"); err == nil {
		t.Fatal("0644 KEK file accepted")
	}
	// 符号链接 → 拒。
	writeKEKFile(t, dir, "real", pyKEKKey, 0o600)
	if err := os.Symlink(filepath.Join(dir, "real.b64"), filepath.Join(dir, "link.b64")); err == nil {
		if _, err := c.SealWithKEK("x", "link"); err == nil {
			t.Fatal("symlinked KEK file accepted")
		}
	}
	// key_id 含 .. → 拒。
	if _, err := c.SealWithKEK("x", ".."); err == nil {
		t.Fatal("dotdot key_id accepted")
	}
	// 不存在的 key_id → 拒。
	if _, err := c.SealWithKEK("x", "ghost"); err == nil {
		t.Fatal("missing KEK file accepted")
	}
}

type fakeStore struct {
	row *CredentialRow
	err error
}

func (f fakeStore) SourceCredentialRow(context.Context, int64) (*CredentialRow, error) {
	return f.row, f.err
}

func TestLoadSourceCredentialSemantics(t *testing.T) {
	c := New(pySecret, "", nil)
	ctx := context.Background()
	// 无行 → 未找到（调用方回落旧路径）。
	if _, found, err := c.LoadSourceCredential(ctx, fakeStore{}, 7); found || err != nil {
		t.Fatalf("no row: found=%v err=%v", found, err)
	}
	// 空密封 → 未找到。
	if _, found, err := c.LoadSourceCredential(ctx, fakeStore{row: &CredentialRow{}}, 7); found || err != nil {
		t.Fatalf("empty row: found=%v err=%v", found, err)
	}
	// 正常行 → 明文。
	plain, found, err := c.LoadSourceCredential(ctx,
		fakeStore{row: &CredentialRow{SealedCredential: pyFernetSeal, KeyID: "fernet-v1", Status: "active"}}, 7)
	if err != nil || !found || plain != "hello-凭据-123" {
		t.Fatalf("good row: %q %v %v", plain, found, err)
	}
	// 非 active 仍返回明文。
	plain, found, err = c.LoadSourceCredential(ctx,
		fakeStore{row: &CredentialRow{SealedCredential: pyFernetSeal, KeyID: "fernet-v1", Status: "disabled"}}, 7)
	if err != nil || !found || plain != "hello-凭据-123" {
		t.Fatalf("inactive row: %q %v %v", plain, found, err)
	}
	// 有行解不开 → 上抛，绝不回落。
	if _, found, err := c.LoadSourceCredential(ctx,
		fakeStore{row: &CredentialRow{SealedCredential: "kek-v1:abc", KeyID: "main"}}, 7); err == nil || found {
		t.Fatalf("broken row: found=%v err=%v", found, err)
	}
}
