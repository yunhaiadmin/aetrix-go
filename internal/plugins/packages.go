package plugins

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// 本文件移植 cedar backend/plugins/packages.py + signing_util.py：
// 插件包（zip 容器）验签与安装。一期只放行官方签名路径。
//
// 签名对象 = sha256(canonical(manifest) + "\n" + files.sha256 原始
// 字节)，Ed25519；canonical = sort_keys + 紧凑分隔符 +
// ensure_ascii=False（见 jsonhelp.go 的 CanonicalJSON，全仓签名口径
// 只此一套，与 license 验签同源）。

const (
	MaxPackageBytes = 20 * 1024 * 1024
	MaxFileBytes    = 10 * 1024 * 1024
	MaxFiles        = 500
)

var metaFiles = map[string]bool{
	"manifest.json": true, "files.sha256": true, "signature.sig": true,
}

// PackageError 包非法/验签失败：安装直接拒绝，不落任何状态。
type PackageError struct{ Msg string }

func (e *PackageError) Error() string { return e.Msg }

// OfficialPubkeyB64 官方公钥（env 注入，缺省空 = 拒绝安装）。
func OfficialPubkeyB64() string {
	return strings.TrimSpace(os.Getenv("AETRIX_PLUGIN_OFFICIAL_PUBKEY"))
}

// PluginRoot 插件落盘根（env AETRIX_PLUGIN_DIR，缺省 cwd/plugins_data）。
func PluginRoot() string {
	if raw := strings.TrimSpace(os.Getenv("AETRIX_PLUGIN_DIR")); raw != "" {
		return raw
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "plugins_data"
	}
	return filepath.Join(cwd, "plugins_data")
}

// SigningDigest 签名摘要：sha256(canonical(manifest) + "\n" + files.sha256)。
func SigningDigest(manifestDict map[string]any, filesSha256 []byte) []byte {
	h := sha256.New()
	h.Write(CanonicalJSON(manifestDict))
	h.Write([]byte("\n"))
	h.Write(filesSha256)
	return h.Sum(nil)
}

// VerifySignature Ed25519 验签：对不上（篡改/换钥/坏钥）一律 false。
func VerifySignature(message []byte, signatureB64, pubkeyB64 string) bool {
	pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pubkeyB64))
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return false
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(signatureB64))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(pub), message, sig)
}

// SignMessage Ed25519 签名（测试/打包用），私钥为 raw 32 字节 b64。
func SignMessage(message []byte, privateKeyB64 string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(privateKeyB64))
	if err != nil || len(raw) != ed25519.SeedSize {
		return "", fmt.Errorf("私钥非法")
	}
	priv := ed25519.NewKeyFromSeed(raw)
	return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, message)), nil
}

// GenerateKeypair 生成 Ed25519 密钥对，返回 (私钥 b64, 公钥 b64)。
func GenerateKeypair() (string, string, error) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(priv.Seed()),
		base64.StdEncoding.EncodeToString(pub), nil
}

// FilesDigestText 对齐 _files_digest_text：按名排序、每行
// "{sha256hex}  {name}"、有行时尾随换行。
func FilesDigestText(files map[string][]byte) string {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		sum := sha256.Sum256(files[n])
		b.WriteString(hex.EncodeToString(sum[:]))
		b.WriteString("  ")
		b.WriteString(n)
		b.WriteString("\n")
	}
	return b.String()
}

func safeName(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(name, "/") || strings.HasPrefix(name, "../") || strings.Contains(name, "/../") {
		return "", &PackageError{Msg: fmt.Sprintf("包内路径非法：%s", name)}
	}
	return name, nil
}

// VerifiedPackage 是验包通过的产物。
type VerifiedPackage struct {
	Manifest     *Manifest
	ManifestDict map[string]any
	Files        map[string][]byte // 非元文件
	Meta         map[string][]byte // files.sha256 / signature.sig 原文
}

// VerifyPackage 验包（对齐 verify_package）。pubkeyB64 为 nil 时取 env。
func VerifyPackage(data []byte, pubkeyB64 *string) (*VerifiedPackage, error) {
	if len(data) == 0 || len(data) > MaxPackageBytes {
		return nil, &PackageError{Msg: "包为空或超过大小上限"}
	}
	pubkey := OfficialPubkeyB64()
	if pubkeyB64 != nil {
		pubkey = *pubkeyB64
	}
	if pubkey == "" {
		return nil, &PackageError{Msg: "官方公钥未配置（AETRIX_PLUGIN_OFFICIAL_PUBKEY），拒绝安装"}
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, &PackageError{Msg: "不是合法的 zip 插件包"}
	}
	if len(zr.File) > MaxFiles {
		return nil, &PackageError{Msg: "包内文件过多"}
	}
	raw := map[string][]byte{}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		name, err := safeName(f.Name)
		if err != nil {
			return nil, err
		}
		if f.UncompressedSize64 > MaxFileBytes {
			return nil, &PackageError{Msg: fmt.Sprintf("单个文件过大：%s", name)}
		}
		rc, err := f.Open()
		if err != nil {
			return nil, &PackageError{Msg: "不是合法的 zip 插件包"}
		}
		var buf bytes.Buffer
		if _, err := buf.ReadFrom(rc); err != nil {
			rc.Close()
			return nil, &PackageError{Msg: "不是合法的 zip 插件包"}
		}
		rc.Close()
		raw[name] = buf.Bytes()
	}
	for meta := range metaFiles {
		if _, ok := raw[meta]; !ok {
			return nil, &PackageError{Msg: fmt.Sprintf("包内缺少 %s", meta)}
		}
	}
	manifestValue := ParseJSONValue(string(raw["manifest.json"]))
	if manifestValue == nil {
		// Python 先 decode utf-8 再 json.loads，两类失败同文案
		// （JSON 文本为 null 时 loads 得 None，parse_manifest 报
		// 「必须是 JSON 对象」——与解析失败区分）。
		if strings.TrimSpace(string(raw["manifest.json"])) != "null" {
			return nil, &PackageError{Msg: "manifest.json 不是合法 JSON"}
		}
	}
	manifestDict, _ := manifestValue.(map[string]any)
	manifest, err := ParseManifest(manifestValue)
	if err != nil {
		return nil, err
	}
	listed := map[string]string{}
	for _, line := range strings.Split(string(raw["files.sha256"]), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		digest, fname, found := strings.Cut(line, "  ")
		if !found {
			// Python partition 无分隔时 fname=""、digest=整行；集合
			// 比对必然不一致，走下面的不一致分支。
			listed[""] = strings.TrimSpace(line)
			continue
		}
		listed[strings.TrimSpace(fname)] = strings.TrimSpace(digest)
	}
	payloadFiles := map[string][]byte{}
	for n, b := range raw {
		if !metaFiles[n] {
			payloadFiles[n] = b
		}
	}
	if len(listed) != len(payloadFiles) {
		return nil, &PackageError{Msg: "files.sha256 与包内文件集合不一致"}
	}
	for n := range payloadFiles {
		if _, ok := listed[n]; !ok {
			return nil, &PackageError{Msg: "files.sha256 与包内文件集合不一致"}
		}
	}
	for fname, blob := range payloadFiles {
		sum := sha256.Sum256(blob)
		if hex.EncodeToString(sum[:]) != listed[fname] {
			return nil, &PackageError{Msg: fmt.Sprintf("文件哈希不符（包被篡改）：%s", fname)}
		}
	}
	if _, ok := payloadFiles["plugin/__init__.py"]; !ok {
		return nil, &PackageError{Msg: "包内缺少 plugin/__init__.py"}
	}
	signature := strings.TrimSpace(strings.Map(func(r rune) rune {
		if r > 127 {
			return -1
		}
		return r
	}, string(raw["signature.sig"])))
	if signature == "" {
		return nil, &PackageError{Msg: "包未签名（一期只放行官方签名包）"}
	}
	digest := SigningDigest(manifestDict, raw["files.sha256"])
	if !VerifySignature(digest, signature, pubkey) {
		return nil, &PackageError{Msg: "签名验签失败（非官方签名或包被篡改）"}
	}
	meta := map[string][]byte{}
	for name := range metaFiles {
		if name != "manifest.json" {
			meta[name] = raw[name]
		}
	}
	return &VerifiedPackage{
		Manifest: manifest, ManifestDict: manifestDict,
		Files: payloadFiles, Meta: meta,
	}, nil
}

// BuildPackage 组一个已签名的插件包（测试/商店打包用，对齐
// build_package 的字节布局）。
func BuildPackage(manifestDict map[string]any, files map[string][]byte, privateKeyB64 string) ([]byte, error) {
	if _, err := ParseManifest(manifestDict); err != nil {
		return nil, err
	}
	norm := map[string][]byte{}
	for k, v := range files {
		norm[strings.ReplaceAll(k, "\\", "/")] = v
	}
	if _, ok := norm["plugin/__init__.py"]; !ok {
		return nil, &PackageError{Msg: "包内缺少 plugin/__init__.py"}
	}
	digestText := FilesDigestText(norm)
	signature, err := SignMessage(SigningDigest(manifestDict, []byte(digestText)), privateKeyB64)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	writeEntry := func(name string, blob []byte) error {
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		_, err = w.Write(blob)
		return err
	}
	manifestJSON := dumpIndent2(manifestDict)
	if err := writeEntry("manifest.json", []byte(manifestJSON)); err != nil {
		return nil, err
	}
	if err := writeEntry("files.sha256", []byte(digestText)); err != nil {
		return nil, err
	}
	if err := writeEntry("signature.sig", []byte(signature)); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(norm))
	for n := range norm {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if err := writeEntry(n, norm[n]); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// dumpIndent2 对齐 json.dumps(v, ensure_ascii=False, indent=2)。
// 键序按 map 排序（Python 按 dict 插入序；解析后等价，签名摘要走
// canonical 排序口径不受影响）。
func dumpIndent2(v any) string {
	var buf bytes.Buffer
	writeIndentValue(&buf, v, 0)
	return buf.String()
}

func writeIndentValue(buf *bytes.Buffer, v any, depth int) {
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 {
			buf.WriteString("{}")
			return
		}
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteString("{\n")
		for i, k := range keys {
			buf.WriteString(strings.Repeat("  ", depth+1))
			writePyString(buf, k)
			buf.WriteString(": ")
			writeIndentValue(buf, t[k], depth+1)
			if i < len(keys)-1 {
				buf.WriteByte(',')
			}
			buf.WriteByte('\n')
		}
		buf.WriteString(strings.Repeat("  ", depth))
		buf.WriteByte('}')
	case []any:
		if len(t) == 0 {
			buf.WriteString("[]")
			return
		}
		buf.WriteString("[\n")
		for i, e := range t {
			buf.WriteString(strings.Repeat("  ", depth+1))
			writeIndentValue(buf, e, depth+1)
			if i < len(t)-1 {
				buf.WriteByte(',')
			}
			buf.WriteByte('\n')
		}
		buf.WriteString(strings.Repeat("  ", depth))
		buf.WriteByte(']')
	default:
		writeCompactScalar(buf, v)
	}
}

// InstallPackage 验签 → 落盘版本目录 → 登记注册表（Registry 方法，
// 事务口径对齐 Python 函数内 commit）。失败不落任何状态。
func (r *Registry) InstallPackage(ctx context.Context, data []byte, source string, pubkeyB64 *string) (*Row, error) {
	verified, err := VerifyPackage(data, pubkeyB64)
	if err != nil {
		return nil, err
	}
	manifest := verified.Manifest
	existing, err := r.GetRow(ctx, nil, manifest.ID)
	if err != nil {
		return nil, err
	}
	if existing != nil && existing.Source == SourceBuiltin {
		return nil, &PackageError{Msg: "内置插件不允许被安装包覆盖"}
	}
	target := filepath.Join(PluginRoot(), manifest.ID, manifest.Version)
	if _, err := os.Stat(target); err == nil {
		if err := os.RemoveAll(target); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return nil, err
	}
	for name, blob := range verified.Files {
		dest := filepath.Join(target, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dest, blob, 0o644); err != nil {
			return nil, err
		}
	}
	// 清单原文与签名材料一并落盘，供启用时复验。
	if err := os.WriteFile(filepath.Join(target, "manifest.json"),
		[]byte(dumpIndent2(verified.ManifestDict)), 0o644); err != nil {
		return nil, err
	}
	for metaName, metaBlob := range verified.Meta {
		if err := os.WriteFile(filepath.Join(target, metaName), metaBlob, 0o644); err != nil {
			return nil, err
		}
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	now := NowWall()
	status := StatusDisabled
	if manifest.DefaultEnabled {
		status = StatusEnabled
	}
	if existing == nil {
		_, err = tx.Exec(ctx,
			`INSERT INTO plugin_registry (id, name, version, status, runtime, signature_status, source, manifest_json, config_json, install_path, error_count, last_error, installed_at, updated_at)
			 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,'{}',$9,0,NULL,$10,$10)`,
			manifest.ID, manifest.Name, manifest.Version, status,
			manifest.Runtime, SignOfficial, source, manifest.ToDictJSON(),
			target, now)
		if err != nil {
			return nil, err
		}
	} else {
		_, err = tx.Exec(ctx,
			`UPDATE plugin_registry SET name=$2, version=$3, runtime=$4, signature_status=$5, source=$6, manifest_json=$7, install_path=$8, last_error=NULL, updated_at=$9 WHERE id=$1`,
			manifest.ID, manifest.Name, manifest.Version, manifest.Runtime,
			SignOfficial, source, manifest.ToDictJSON(), target, now)
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	r.InvalidateStatusCache()
	return r.GetRow(ctx, nil, manifest.ID)
}

// VerifyInstalled 启用前复验已落盘的包（对齐 verify_installed）。
func VerifyInstalled(row *Row) (bool, string) {
	if row == nil || row.InstallPath == nil || *row.InstallPath == "" {
		return false, "缺少安装目录"
	}
	root := *row.InstallPath
	manifestFile := filepath.Join(root, "manifest.json")
	shaFile := filepath.Join(root, "files.sha256")
	sigFile := filepath.Join(root, "signature.sig")
	for _, f := range []string{manifestFile, shaFile, sigFile} {
		if _, err := os.Stat(f); err != nil {
			return false, "安装目录不完整（缺清单或签名材料）"
		}
	}
	manifestBytes, err := os.ReadFile(manifestFile)
	if err != nil {
		return false, "已装清单损坏"
	}
	manifestDict := ParseJSONMap(string(manifestBytes))
	if manifestDict == nil {
		return false, "已装清单损坏"
	}
	files := map[string][]byte{}
	walkErr := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if metaFiles[rel] {
			return nil
		}
		blob, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[rel] = blob
		return nil
	})
	if walkErr != nil {
		return false, "已装文件哈希与签名清单不一致"
	}
	listedBytes, err := os.ReadFile(shaFile)
	if err != nil {
		return false, "安装目录不完整（缺清单或签名材料）"
	}
	if string(listedBytes) != FilesDigestText(files) {
		return false, "已装文件哈希与签名清单不一致"
	}
	pubkey := OfficialPubkeyB64()
	if pubkey == "" {
		return false, "官方公钥未配置"
	}
	sigBytes, err := os.ReadFile(sigFile)
	if err != nil {
		return false, "安装目录不完整（缺清单或签名材料）"
	}
	signature := strings.TrimSpace(string(sigBytes))
	digest := SigningDigest(manifestDict, listedBytes)
	if !VerifySignature(digest, signature, pubkey) {
		return false, "已装包验签失败"
	}
	return true, ""
}
