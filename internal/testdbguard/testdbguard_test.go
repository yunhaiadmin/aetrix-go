package testdbguard

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckLoopbackAllowed(t *testing.T) {
	for _, dsn := range []string{
		"postgres://postgres@127.0.0.1:5432/aetrix_test",
		"postgres://postgres@localhost:5432/aetrix_test",
		"postgres://postgres@[::1]:5432/aetrix_test",
		"postgres://postgres@127.0.0.2:5432/aetrix_test",
		"postgres:///aetrix_test?host=/var/run/postgresql",
		"host=127.0.0.1 port=5432 dbname=aetrix_test",
		"host=/var/run/postgresql dbname=aetrix_test",
		"dbname=aetrix_test",
	} {
		if err := Check(dsn); err != nil {
			t.Errorf("Check(%q) = %v, want nil", dsn, err)
		}
	}
}

func TestCheckNonLoopbackRejected(t *testing.T) {
	for _, dsn := range []string{
		"postgres://postgres@db.internal:5432/prod",
		"postgres://postgres@10.0.0.5:5432/prod",
		"postgres://postgres@127.0.0.1,db.internal:5432/prod",
		"host=db.internal dbname=prod",
		"host='db.internal' dbname=prod",
	} {
		if err := Check(dsn); err == nil {
			t.Errorf("Check(%q) = nil, want 非回环拒绝", dsn)
		}
	}
}

// 覆盖守卫：凡含 MB_TEST_DATABASE_URL 真库用例的包，必须有
// testdbguard_test.go blank import 护栏，新包漏加即红。
func TestGuardCoverageAllTestDBPackages(t *testing.T) {
	root := filepath.Join("..", "..", "internal")
	dirs := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte("MB_TEST_DATABASE_URL")) {
			dirs[filepath.Dir(path)] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) == 0 {
		t.Fatal("未扫到任何真库测试包，守卫失效")
	}
	for dir := range dirs {
		if _, err := os.Stat(filepath.Join(dir, "testdbguard_test.go")); err != nil {
			t.Errorf("%s 含真库用例但缺 testdbguard_test.go 护栏", dir)
		}
	}
}
