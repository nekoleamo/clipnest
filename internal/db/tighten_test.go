package db

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOpenFailsWhenTightenFails 收紧库文件权限失败不能吞掉：同机别的账号能读走整份历史。
func TestOpenFailsWhenTightenFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.db")
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	orig := chmodFile
	chmodFile = func(string, os.FileMode) error { return errors.New("chmod 被拒") }
	defer func() { chmodFile = orig }()
	conn, err := Open(path)
	if err == nil {
		if conn != nil {
			conn.Close()
		}
		t.Fatal("chmod 失败时 Open 应当报错，不能静默放过")
	}
	if !strings.Contains(err.Error(), "收紧库文件权限") {
		t.Fatalf("错误信息应指出收紧失败：%v", err)
	}
}
