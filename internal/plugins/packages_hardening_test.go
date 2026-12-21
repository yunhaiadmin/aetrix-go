package plugins

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rebuildZip 按原条目重打 zip，transform 可改写单个条目内容。
func rebuildZip(t *testing.T, data []byte, transform func(name string, content []byte) []byte) []byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if transform != nil {
			content = transform(f.Name, content)
		}
		w, err := zw.Create(f.Name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// patchZipUncompressedSize 篡改中央目录/本地头里指定条目的
// UncompressedSize64（模拟伪造 header 的压缩炸弹）。
func patchZipUncompressedSize(t *testing.T, data []byte, name string, size uint32) []byte {
	t.Helper()
	out := append([]byte(nil), data...)
	centralSig := []byte{0x50, 0x4b, 0x01, 0x02}
	localSig := []byte{0x50, 0x4b, 0x03, 0x04}
	found := false
	for i := 0; i+46 <= len(out); i++ {
		if !bytes.Equal(out[i:i+4], centralSig) {
			continue
		}
		nameLen := int(binary.LittleEndian.Uint16(out[i+28 : i+30]))
		if i+46+nameLen > len(out) || string(out[i+46:i+46+nameLen]) != name {
			continue
		}
		binary.LittleEndian.PutUint32(out[i+24:i+28], size)
		localOff := int(binary.LittleEndian.Uint32(out[i+42 : i+46]))
		if localOff+30 <= len(out) && bytes.Equal(out[localOff:localOff+4], localSig) {
			binary.LittleEndian.PutUint32(out[localOff+22:localOff+26], size)
		}
		found = true
	}
	if !found {
		t.Fatalf("zip entry %s not found", name)
	}
	return out
}

// 未验签的超大条目必须在解压业务文件之前被拒（报错落在签名阶段，
// 而不是「单个文件过大」——说明业务条目一个字节都没解压）。
func TestPackageRejectsUnverifiedBombBeforeDecompress(t *testing.T) {
	priv, pub, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	data, err := BuildPackage(testManifestDict(), map[string][]byte{
		"plugin/__init__.py": []byte("# demo\n"),
		"plugin/huge.bin":    make([]byte, MaxFileBytes+4096),
	}, priv)
	if err != nil {
		t.Fatal(err)
	}

	// 未签名：signature.sig 置空。
	unsigned := rebuildZip(t, data, func(name string, content []byte) []byte {
		if name == "signature.sig" {
			return nil
		}
		return content
	})
	if _, err := VerifyPackage(unsigned, &pub); err == nil || !strings.Contains(err.Error(), "包未签名") {
		t.Fatalf("unsigned bomb err = %v, want 包未签名", err)
	}

	// 错公钥：验签失败。
	_, otherPub, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPackage(data, &otherPub); err == nil || !strings.Contains(err.Error(), "签名验签失败") {
		t.Fatalf("wrong-key bomb err = %v, want 签名验签失败", err)
	}
}

// 已签名包内多条业务文件累计解压超 64MB 上限必须被拒。
func TestPackageRejectsCumulativeUnpackedOverflow(t *testing.T) {
	priv, pub, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{"plugin/__init__.py": []byte("# demo\n")}
	// 6 × 10MiB + 5MiB = 65MiB > MaxUnpackedBytes(64MiB)，单文件不超限。
	for i := 0; i < 6; i++ {
		files[fmt.Sprintf("plugin/big%d.bin", i)] = make([]byte, MaxFileBytes)
	}
	files["plugin/tail.bin"] = make([]byte, MaxFileBytes/2)
	data, err := BuildPackage(testManifestDict(), files, priv)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) > MaxPackageBytes {
		t.Fatalf("压缩后包体 %d 超过 MaxPackageBytes，测试夹具失效", len(data))
	}
	if _, err := VerifyPackage(data, &pub); err == nil ||
		!strings.Contains(err.Error(), "解压总大小超过上限") {
		t.Fatalf("cumulative overflow err = %v, want 解压总大小超过上限", err)
	}
}

// 伪造 zip header（声称很小、实际解压超单文件上限）也必须被
// io.LimitReader 硬截断拒绝，不能只信 UncompressedSize64。
func TestPackageRejectsLyingZipHeader(t *testing.T) {
	priv, pub, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	data, err := BuildPackage(testManifestDict(), map[string][]byte{
		"plugin/__init__.py": []byte("# demo\n"),
		"plugin/liar.bin":    make([]byte, MaxFileBytes+4096),
	}, priv)
	if err != nil {
		t.Fatal(err)
	}
	lying := patchZipUncompressedSize(t, data, "plugin/liar.bin", 1024)
	// Go 1.27 的 archive/zip 自身也会在解压超过 header 声称大小时报
	// ErrFormat；无论哪一层先拦，都必须拒绝且不能放行安装。
	if _, err := VerifyPackage(lying, &pub); err == nil ||
		(!strings.Contains(err.Error(), "单个文件过大") &&
			!strings.Contains(err.Error(), "不是合法的 zip 插件包")) {
		t.Fatalf("lying header err = %v, want rejection", err)
	}
}

// 元文件本身也受小上限约束（验签前不解压超大 manifest.json）。
func TestPackageRejectsOversizedMeta(t *testing.T) {
	_, pub, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := map[string][]byte{
		"manifest.json":      bytes.Repeat([]byte(" "), MaxMetaFileBytes+1),
		"files.sha256":       []byte(""),
		"signature.sig":      []byte(""),
		"plugin/__init__.py": []byte("# demo\n"),
	}
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPackage(buf.Bytes(), &pub); err == nil ||
		!strings.Contains(err.Error(), "单个文件过大：manifest.json") {
		t.Fatalf("oversized meta err = %v, want 单个文件过大：manifest.json", err)
	}
}

// 正常签名插件包验包 → 落盘安装 → VerifyInstalled 复验通过。
func TestPackageSignedInstallWritesFilesAndVerifies(t *testing.T) {
	priv, pub, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	data := buildValid(t, priv)
	vp, err := VerifyPackage(data, &pub)
	if err != nil {
		t.Fatalf("VerifyPackage: %v", err)
	}
	target := filepath.Join(t.TempDir(), vp.Manifest.ID, vp.Manifest.Version)
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writePackageFiles(target, vp); err != nil {
		t.Fatalf("writePackageFiles: %v", err)
	}
	checks := map[string]string{
		"plugin/__init__.py": "# demo\n",
		"plugin/main.py":     "X = 1\n",
	}
	for rel, want := range checks {
		got, err := os.ReadFile(filepath.Join(target, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("installed %s: %v", rel, err)
		}
		if string(got) != want {
			t.Fatalf("installed %s = %q, want %q", rel, got, want)
		}
	}
	for _, meta := range []string{"manifest.json", "files.sha256", "signature.sig"} {
		if _, err := os.Stat(filepath.Join(target, meta)); err != nil {
			t.Fatalf("missing installed meta %s: %v", meta, err)
		}
	}
	t.Setenv("AETRIX_PLUGIN_OFFICIAL_PUBKEY", pub)
	row := &Row{ID: vp.Manifest.ID, InstallPath: &target}
	if ok, reason := VerifyInstalled(row); !ok {
		t.Fatalf("VerifyInstalled = false: %s", reason)
	}
}
