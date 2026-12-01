package plugins

import (
	"archive/zip"
	"bytes"
	"strings"
	"testing"
)

func testManifestDict() map[string]any {
	return map[string]any{
		"id": "example.demo", "name": "演示插件", "version": "1.0.0",
		"core_api": ">=1.0 <2.0", "runtime": "inprocess",
		"entry": "plugin", "capabilities": []any{"routes"},
		"permissions": []any{}, "config_spec": []any{},
		"data_scope": []any{}, "default_enabled": true,
	}
}

func buildValid(t *testing.T, priv string) []byte {
	t.Helper()
	data, err := BuildPackage(testManifestDict(), map[string][]byte{
		"plugin/__init__.py": []byte("# demo\n"),
		"plugin/main.py":     []byte("X = 1\n"),
	}, priv)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestPackageRoundtrip(t *testing.T) {
	priv, pub, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	data := buildValid(t, priv)
	vp, err := VerifyPackage(data, &pub)
	if err != nil {
		t.Fatal(err)
	}
	if vp.Manifest.ID != "example.demo" || vp.Manifest.Version != "1.0.0" {
		t.Fatalf("manifest = %+v", vp.Manifest)
	}
	if len(vp.Files) != 2 {
		t.Fatalf("files = %v", vp.Files)
	}
	// files.sha256 文本形态：`{hex}  {name}` 两空格、排序、尾随换行。
	txt := FilesDigestText(vp.Files)
	lines := strings.Split(strings.TrimSuffix(txt, "\n"), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "  plugin/__init__.py") {
		t.Fatalf("digest text = %q", txt)
	}
}

func TestPackageTamperedFile(t *testing.T) {
	priv, pub, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	data := buildValid(t, priv)
	// 重打包：改一个文件内容但保留原 files.sha256/signature。
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	zr, _ := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	for _, f := range zr.File {
		rc, _ := f.Open()
		content := make([]byte, 0)
		tmp := make([]byte, 4096)
		for {
			n, rerr := rc.Read(tmp)
			content = append(content, tmp[:n]...)
			if rerr != nil {
				break
			}
		}
		rc.Close()
		if f.Name == "plugin/main.py" {
			content = []byte("X = 2\n")
		}
		w, _ := zw.Create(f.Name)
		_, _ = w.Write(content)
	}
	_ = zw.Close()
	_, err = VerifyPackage(buf.Bytes(), &pub)
	if err == nil || !strings.Contains(err.Error(), "文件哈希不符") {
		t.Fatalf("err = %v", err)
	}
}

func TestPackageWrongKeyAndUnsigned(t *testing.T) {
	priv, pub, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	_, otherPub, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	data := buildValid(t, priv)
	if _, err := VerifyPackage(data, &otherPub); err == nil ||
		!strings.Contains(err.Error(), "签名验签失败") {
		t.Fatalf("wrong key err = %v", err)
	}
	// 无公钥（env 也为空）→ 拒绝。
	if _, err := VerifyPackage(data, nil); err == nil ||
		!strings.Contains(err.Error(), "官方公钥未配置") {
		t.Fatalf("no pubkey err = %v", err)
	}
	// 非 zip。
	if _, err := VerifyPackage([]byte("not a zip"), &pub); err == nil ||
		!strings.Contains(err.Error(), "不是合法的 zip 插件包") {
		t.Fatalf("non-zip err = %v", err)
	}
}

func TestPackageMissingInit(t *testing.T) {
	priv, _, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	// 打包层先拦（与 Python build_package 同口径）。
	if _, err := BuildPackage(testManifestDict(), map[string][]byte{
		"plugin/main.py": []byte("X = 1\n"),
	}, priv); err == nil || !strings.Contains(err.Error(), "__init__.py") {
		t.Fatalf("build err = %v", err)
	}
}
