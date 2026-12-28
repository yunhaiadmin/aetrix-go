package plugins

import (
	"archive/zip"
	"bytes"
	"io"
	"strings"
	"testing"
)

// 归一化重名（plugin//main.py 与 plugin/main.py、./ 前缀）必须在
// 定位阶段按重复文件拒绝，不能靠 files.sha256 集合不一致兜底，
// 更不能落盘时互相覆盖。
func TestVerifyPackageNormalizedDuplicateRejected(t *testing.T) {
	priv, pub, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	data := buildValid(t, priv)
	// 在原包基础上追加归一化后与 plugin/main.py 重名的条目。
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
		w, err := zw.Create(f.Name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	w, err := zw.Create("plugin//main.py")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("X = 2\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPackage(buf.Bytes(), &pub); err == nil ||
		!strings.Contains(err.Error(), "重复") {
		t.Fatalf("归一化重名应按重复文件拒绝，got err=%v", err)
	}
}

// 带 ./ 前缀的元文件/业务文件应归一化后正常验包（打包工具兼容）。
func TestVerifyPackageDotSlashNamesNormalized(t *testing.T) {
	priv, pub, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	data := buildValid(t, priv)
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
		w, err := zw.Create("./" + f.Name)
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
	vp, err := VerifyPackage(buf.Bytes(), &pub)
	if err != nil {
		t.Fatalf("./ 前缀包应归一化验过：%v", err)
	}
	if _, ok := vp.Files["plugin/__init__.py"]; !ok {
		t.Fatalf("归一化后文件集不符：%v", vp.Files)
	}
}

// manifest 超 1MiB（大 config_spec/多语言文案）不应被元文件上限误杀；
// 上限放宽到 4MiB 后仍是验签前有界读取。
func TestVerifyPackageLargeManifestWithinLimit(t *testing.T) {
	priv, pub, err := GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	manifest := testManifestDict()
	manifest["description"] = strings.Repeat("x", 1536*1024)
	data, err := BuildPackage(manifest, map[string][]byte{
		"plugin/__init__.py": []byte("# demo\n"),
	}, priv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPackage(data, &pub); err != nil {
		t.Fatalf("1.5MiB manifest 应验过：%v", err)
	}
}

// safeName 必须拒绝裸 .. 与 a/.. 等归一化后逃逸/指向目录的路径。
func TestSafeNameRejectsDotDot(t *testing.T) {
	for _, name := range []string{"..", "plugin/..", "a/../b", "../x", "/abs", ".", "./"} {
		if _, err := safeName(name); err == nil {
			t.Errorf("safeName(%q) 应拒绝", name)
		}
	}
	if got, err := safeName("./plugin//main.py"); err != nil || got != "plugin/main.py" {
		t.Errorf("safeName 归一化 = %q, %v", got, err)
	}
}
