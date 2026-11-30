// Package mountcreds 是 E6（mount_source_credentials）的 Go 兼容层，
// 逐项对齐 cedar-stack 的 backend/mount_credentials.py：
//   - fernet-v1（现行默认）：密钥 = SHA256(SECRET_KEY 的 UTF-8
//     字节)，信封 "fernet-v1:" + Fernet token；
//   - kek-v1（新写入格式）：密钥文件按行上 key_id 定位
//     （$MOUNT_KEK_DIR/<key_id>.b64，内容为 urlsafe-base64 Fernet
//     密钥），信封 "kek-v1:" + Fernet token；
//   - 双读分发严格按前缀，不猜不回落；有行解不开抛 SealedError
//     （调用方绝不许回落旧路径继续跑——读错凭据比报错更危险）。
//
// 写侧同样双格式：不带 key_id 走 fernet-v1、带 key_id 走 kek-v1，
// 与 Python seal_source_credential 同口径。生产现况（2026-11-30
// parent 实查）：mount_credentials 0 行、user_storage_bindings
// 0 行，兼容层当前零行可读，对拍靠合成样本钉死。
package mountcreds

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/yunhaiadmin/aetrix-go/internal/fernet"
)

// SealedError 对应 mount_credentials.SealedSecretError：有凭据行但
// 解不开（格式未知/密钥缺失/信封损坏）。调用方必须上抛，禁止回落。
type SealedError struct{ Msg string }

func (e *SealedError) Error() string { return e.Msg }

// KEKError 对应 mount_credentials.KEKError（load_kek 的失败形态，
// 是 SealedError 的同族错误，合并为 SealedError 上抛）。
type KEKError struct{ Msg string }

func (e *KEKError) Error() string { return e.Msg }

const (
	fernetPrefix = "fernet-v1:"
	kekPrefix    = "kek-v1:"
	// legacyKeyID 是旧格式行上 key_id 列的固定值。
	legacyKeyID = "fernet-v1"
)

// keyIDPattern 对应 mount_credentials._KEY_ID_RE。
var keyIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.\-]{0,63}$`)

// Creds 是兼容层的配置与 KEK 内存缓存（对应 Python 的模块级
// _KEK_CACHE）。secretKey 对应应用 SECRET_KEY；kekDir 对应
// MOUNT_KEK_DIR（空 = 未配置 KEK）。
type Creds struct {
	secretKey string
	kekDir    string
	log       *slog.Logger

	mu       sync.Mutex
	kekCache map[string]kekCacheEntry
}

type kekCacheEntry struct {
	mtimeNs int64
	size    int64
	key     []byte // Fernet 32B 密钥字节
}

// New 建兼容层。kekDir 取 env MOUNT_KEK_DIR（strip，空即未配置）。
func New(secretKey, kekDir string, log *slog.Logger) *Creds {
	if log == nil {
		log = slog.Default()
	}
	return &Creds{
		secretKey: secretKey,
		kekDir:    strings.TrimSpace(kekDir),
		log:       log.With("pkg", "mountcreds"),
		kekCache:  map[string]kekCacheEntry{},
	}
}

// FromEnv 按 Python 口径组装：secretKey 由调用方从应用配置注入
// （对应 security.SECRET_KEY）；MOUNT_KEK_DIR 只认 env。
func FromEnv(secretKey string, getenv func(string) string, log *slog.Logger) *Creds {
	return New(secretKey, getenv("MOUNT_KEK_DIR"), log)
}

// SourceCredentialsEnabled 对应 mount_credentials
// .source_credentials_enabled：env MOUNT_SOURCE_CREDENTIALS_ENABLED
// 经 env_int 读（默认 0），==1 才开。
func SourceCredentialsEnabled(getenv func(string) string) bool {
	raw := strings.TrimSpace(getenv("MOUNT_SOURCE_CREDENTIALS_ENABLED"))
	if raw == "" {
		return false
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return false
	}
	return v == 1
}

// ------------------------------------------------------------ fernet-v1

// legacyKey 对应 security._fernet 的密钥派生：
// urlsafe_b64encode(SHA256(SECRET_KEY utf-8)) 解码后的 32B 摘要
// 本身即 Fernet 密钥。SECRET_KEY 未配时 Python 用进程内随机密钥
// （重启即解不开旧密封）；Go 侧无 SECRET_KEY 时 Unseal/Seal 直接
// 报错（不模拟随机密钥——调用方在装配期就应给齐配置）。
func (c *Creds) legacyKey() ([]byte, error) {
	if c.secretKey == "" {
		return nil, &SealedError{Msg: "SECRET_KEY is not configured"}
	}
	sum := sha256.Sum256([]byte(c.secretKey))
	return sum[:], nil
}

// SealSecret 对应 security.seal_secret（现行默认格式）。
func (c *Creds) SealSecret(plaintext string) (string, error) {
	key, err := c.legacyKey()
	if err != nil {
		return "", err
	}
	token, err := fernet.Encrypt(key, []byte(plaintext))
	if err != nil {
		return "", &SealedError{Msg: err.Error()}
	}
	return fernetPrefix + token, nil
}

// UnsealSecret 对应 security.unseal_secret：只认 fernet-v1: 前缀，
// 无前缀/异前缀/坏信封一律 SealedError，不猜不回落。
func (c *Creds) UnsealSecret(sealed string) (string, error) {
	if !strings.HasPrefix(sealed, fernetPrefix) {
		return "", &SealedError{Msg: "sealed value missing fernet-v1 prefix"}
	}
	key, err := c.legacyKey()
	if err != nil {
		return "", err
	}
	plain, err := fernet.Decrypt(key, strings.TrimPrefix(sealed, fernetPrefix))
	if err != nil {
		return "", &SealedError{Msg: err.Error()}
	}
	return string(plain), nil
}

// ----------------------------------------------------------------- KEK

// loadKEK 对应 mount_credentials.load_kek：$MOUNT_KEK_DIR/
// <key_id>.b64（一行 urlsafe-base64 Fernet 密钥）。fail-closed：
// key_id 非法、目录未配、符号链接、非普通文件、权限非恰 0600、
// 内容非合法密钥一律 KEKError。缓存键 (mtime_ns, size)。
func (c *Creds) loadKEK(keyID string) ([]byte, error) {
	if !keyIDPattern.MatchString(keyID) || strings.Contains(keyID, "..") {
		return nil, &KEKError{Msg: fmt.Sprintf("invalid key_id: %q", keyID)}
	}
	if c.kekDir == "" {
		return nil, &KEKError{Msg: "MOUNT_KEK_DIR is not configured"}
	}
	path := filepath.Join(c.kekDir, keyID+".b64")
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, &KEKError{Msg: fmt.Sprintf("load KEK %q failed: %v", keyID, err)}
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, &KEKError{Msg: fmt.Sprintf("KEK file for %q is not a regular file", keyID)}
	}
	if fi.Mode().Perm() != 0o600 {
		return nil, &KEKError{Msg: fmt.Sprintf("KEK file for %q must have mode 0600, got %04o", keyID, fi.Mode().Perm())}
	}
	mtimeNs := fi.ModTime().UnixNano()
	size := fi.Size()
	c.mu.Lock()
	if ent, ok := c.kekCache[keyID]; ok && ent.mtimeNs == mtimeNs && ent.size == size {
		key := ent.key
		c.mu.Unlock()
		return key, nil
	}
	c.mu.Unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, &KEKError{Msg: fmt.Sprintf("load KEK %q failed: %v", keyID, err)}
	}
	key, err := fernet.KeyFromBase64(strings.TrimSpace(string(raw)))
	if err != nil {
		return nil, &KEKError{Msg: fmt.Sprintf("KEK %q is not a valid Fernet key: %v", keyID, err)}
	}
	c.mu.Lock()
	c.kekCache[keyID] = kekCacheEntry{mtimeNs: mtimeNs, size: size, key: key}
	c.mu.Unlock()
	return key, nil
}

// SealWithKEK 对应 mount_credentials.seal_with_kek。
func (c *Creds) SealWithKEK(plaintext, keyID string) (string, error) {
	key, err := c.loadKEK(keyID)
	if err != nil {
		return "", err
	}
	token, err := fernet.Encrypt(key, []byte(plaintext))
	if err != nil {
		return "", &SealedError{Msg: err.Error()}
	}
	return kekPrefix + token, nil
}

// UnsealWithKEK 对应 mount_credentials.unseal_with_kek：信封不含
// key_id，必须由行上 key_id 列定位密钥。
func (c *Creds) UnsealWithKEK(sealed, keyID string) (string, error) {
	if keyID == "" {
		return "", &SealedError{Msg: "kek-v1 row is missing key_id"}
	}
	if !strings.HasPrefix(sealed, kekPrefix) {
		return "", &SealedError{Msg: "sealed value missing kek-v1 prefix"}
	}
	key, err := c.loadKEK(keyID)
	if err != nil {
		return "", err
	}
	plain, err := fernet.Decrypt(key, strings.TrimPrefix(sealed, kekPrefix))
	if err != nil {
		return "", &SealedError{Msg: err.Error()}
	}
	return string(plain), nil
}

// ------------------------------------------------------------ 行级双读双写

// SealSourceCredential 对应 mount_credentials.seal_source_credential：
// keyID 为 nil 走 fernet-v1 并回 ("...", "fernet-v1")；给定 keyID 走
// KEK 并回 ("...", keyID)。空明文回普通 error（Python ValueError）。
func (c *Creds) SealSourceCredential(plaintext string, keyID *string) (string, string, error) {
	if plaintext == "" {
		return "", "", errors.New("plaintext credential must not be empty")
	}
	if keyID == nil {
		sealed, err := c.SealSecret(plaintext)
		if err != nil {
			return "", "", err
		}
		return sealed, legacyKeyID, nil
	}
	sealed, err := c.SealWithKEK(plaintext, *keyID)
	if err != nil {
		return "", "", err
	}
	return sealed, *keyID, nil
}

// CredentialRow 是 mount_credentials 行的消费子集。
type CredentialRow struct {
	SealedCredential string
	KeyID            string
	Status           string
}

// UnsealCredentialRow 对应 mount_credentials.unseal_credential_row：
// 按信封前缀分发，未知前缀抛 SealedError，绝不猜格式回落。
func (c *Creds) UnsealCredentialRow(row *CredentialRow) (string, error) {
	sealed := ""
	if row != nil {
		sealed = row.SealedCredential
	}
	if sealed == "" {
		return "", &SealedError{Msg: "credential row has empty sealed_credential"}
	}
	switch {
	case strings.HasPrefix(sealed, kekPrefix):
		return c.UnsealWithKEK(sealed, row.KeyID)
	case strings.HasPrefix(sealed, fernetPrefix):
		return c.UnsealSecret(sealed)
	default:
		return "", &SealedError{Msg: "unknown sealed credential format"}
	}
}

// SourceCredentialStore 是 load_source_credential 的行查询口
// （生产实现走 pgx 查 mount_credentials）。
type SourceCredentialStore interface {
	// SourceCredentialRow 查 scope='source' 且 mount_id 命中的首行；
	// 无行回 (nil, nil)。
	SourceCredentialRow(ctx context.Context, mountID int64) (*CredentialRow, error)
}

// LoadSourceCredential 对应 mount_credentials.load_source_credential：
// 无行或 sealed 为空 → ("", false, nil)（调用方回落旧路径）；有行
// 解不开 → SealedError 上抛（绝不回落）；status 非 active 仍返回
// 明文，只记 warning。
func (c *Creds) LoadSourceCredential(ctx context.Context, store SourceCredentialStore, mountID int64) (string, bool, error) {
	row, err := store.SourceCredentialRow(ctx, mountID)
	if err != nil {
		return "", false, err
	}
	if row == nil || row.SealedCredential == "" {
		return "", false, nil
	}
	plain, err := c.UnsealCredentialRow(row)
	if err != nil {
		return "", false, err
	}
	if row.Status != "" && row.Status != "active" {
		c.log.Warn("mountcreds: source credential row is not active; using it anyway",
			"mount_id", mountID, "status", row.Status)
	}
	return plain, true, nil
}
