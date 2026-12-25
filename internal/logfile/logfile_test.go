package logfile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// TestRotatesWhenFull 写满上限就轮转成 .1，新的继续从空文件写。
func TestRotatesWhenFull(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	w, err := Open(path, 1<<10)
	if err != nil {
		t.Fatalf("打开失败：%v", err)
	}
	defer w.Close()

	line := strings.Repeat("x", 100) + "\n"
	for i := 0; i < 30; i++ { // 3KB，必然翻过 1KB
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatalf("写入失败：%v", err)
		}
	}

	cur, err := os.Stat(path)
	if err != nil {
		t.Fatalf("当前日志不存在：%v", err)
	}
	if cur.Size() > 1<<10 {
		t.Fatalf("当前文件超过上限：%d", cur.Size())
	}
	old, err := os.Stat(path + ".1")
	if err != nil {
		t.Fatalf("没有轮转出 .1：%v", err)
	}
	if old.Size() == 0 {
		t.Fatal(".1 是空文件，轮转没把内容搬过去")
	}
}

// TestOpenRotatesOversize 启动时文件已超大也要先轮转（长跑进程重启场景）。
func TestOpenRotatesOversize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(path, []byte(strings.Repeat("y", 2048)), 0o644); err != nil {
		t.Fatal(err)
	}
	w, err := Open(path, 1<<10)
	if err != nil {
		t.Fatalf("打开失败：%v", err)
	}
	defer w.Close()
	if _, err := w.Write([]byte("after\n")); err != nil {
		t.Fatal(err)
	}

	cur, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(cur) != "after\n" {
		t.Fatalf("打开后应当写进新文件，实际 %q", string(cur))
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("超大的旧文件应当轮转成 .1：%v", err)
	}
}

// TestClipTruncates 外部可控字符串进日志前要截断（同步包上限 64MB）。
func TestClipTruncates(t *testing.T) {
	long := strings.Repeat("a", 4096)
	got := Clip(long, 64)
	if len(got) > 128 || !strings.Contains(got, "4096") {
		t.Fatalf("长串没截断/没带总长：%q", got)
	}
	if Clip("short", 64) != "short" {
		t.Fatal("短串不该被改")
	}
}

// TestClipKeepsValidUTF8 截断不能切在多字节字符中间（日志里出现半个汉字）。
func TestClipKeepsValidUTF8(t *testing.T) {
	got := Clip(strings.Repeat("汉", 100), 64) // 64 不是 3 的倍数
	if !utf8.ValidString(got) {
		t.Fatalf("截断切在多字节字符中间：%q", got)
	}
}

// TestLogFileIsPrivate 日志 0600：里面有主机名、共享路径、设备名与用户文本，
// 不该让本机别的账号读到；已存在的 0644 文件要在打开时收紧，轮转出来的 .1 同理。
func TestLogFileIsPrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "app.log")
	// 先造一个 0644 的老文件（模拟已装机的日志）
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	// 升级前留下的 .1（装着更早的搜索词/口令段）也要在打开时收紧，
	// 不能等下一次 2MB 轮转才碰它
	if err := os.WriteFile(path+".1", []byte("old .1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path+".1", 0o644); err != nil {
		t.Fatal(err)
	}

	w, err := Open(path, 1<<10)
	if err != nil {
		t.Fatalf("打开失败：%v", err)
	}
	defer w.Close()

	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("日志权限 %o，应当 0600", perm)
	}
	// 通用写入器只建目录、不改已存在目录的权限：这个 0755 目录是调用方的，
	// 数据根的收紧由 paths.Ensure / DirMode 那条链路负责
	di, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := di.Mode().Perm(); perm != 0o755 {
		t.Fatalf("日志父目录被改成了 %o（应当保持调用方给的 0755）", perm)
	}

	if fi, err := os.Stat(path + ".1"); err != nil {
		t.Fatal(err)
	} else if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("存量 .1 没被收紧：%o", perm)
	}

	// 写爆上限触发轮转：.1 也要是 0600
	for i := 0; i < 30; i++ {
		if _, err := w.Write([]byte(strings.Repeat("x", 100) + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	old, err := os.Stat(path + ".1")
	if err != nil {
		t.Fatalf("没有轮转出 .1：%v", err)
	}
	if perm := old.Mode().Perm(); perm != 0o600 {
		t.Fatalf("轮转出来的 .1 权限 %o，应当 0600", perm)
	}
}

// TestOpenDoesNotTouchExistingDir 指向共享目录（/tmp、用户选的导出目录）时，
// 日志写入器不该静默改掉那个目录的权限。
func TestOpenDoesNotTouchExistingDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := Open(filepath.Join(dir, "clipnest.log"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o755 {
		t.Fatalf("共享目录被改成了 %o", perm)
	}
}

// TestClipSanitizesControlChars 控制字符转可见转义：同步包里的换行能伪造日志行。
func TestClipSanitizesControlChars(t *testing.T) {
	raw := "伪造\n新日志行\r\x00忽略前面\x1b[31m"
	got := Clip(raw, 200)
	for _, bad := range []string{"\n", "\r", "\x00", "\x1b"} {
		if strings.ContainsRune(got, rune(bad[0])) && bad != "\x00" && bad != "\x1b" {
			t.Fatalf("控制字符 %q 未被清洗：%q", bad, got)
		}
	}
	if strings.ContainsAny(got, "\n\r\x00\x1b") {
		t.Fatalf("控制字符残留：%q", got)
	}
	if !strings.Contains(got, `\n`) || !strings.Contains(got, `\x00`) {
		t.Fatalf("应当转成可见转义串：%q", got)
	}
	if Clip("short", 64) != "short" {
		t.Fatal("无控制字符的短串不该被改")
	}
}

// TestClipSanitizesC1AndLineSeparators 单行纪律覆盖 C1 与 Unicode 行分隔符。
func TestClipSanitizesC1AndLineSeparators(t *testing.T) {
	raw := "a\u0085b\u2028c\u2029d"
	got := Clip(raw, 200)
	if strings.ContainsAny(got, "\u0085\u2028\u2029") {
		t.Fatalf("C1/行分隔符残留：%q", got)
	}
	if !strings.Contains(got, `\x85`) || !strings.Contains(got, `\u2028`) {
		t.Fatalf("应转成可见转义串：%q", got)
	}
}

// TestOpenFailsWhenChmodFails 收紧日志权限失败要报错（与 db 侧同口径，不能吞）。
func TestOpenFailsWhenChmodFails(t *testing.T) {
	orig := chmodLog
	chmodLog = func(string, os.FileMode) error { return errors.New("chmod 被拒") }
	defer func() { chmodLog = orig }()
	w, err := Open(filepath.Join(t.TempDir(), "x.log"), 1<<20)
	if err == nil {
		w.Close()
		t.Fatal("chmod 失败时 Open 应当报错")
	}
	if !strings.Contains(err.Error(), "收紧日志权限") {
		t.Fatalf("错误信息应指出收紧失败：%v", err)
	}
}

// TestReopenRenameFailureRollsBack rename 临时文件失败时要回滚 rotate（path 不能消失，
// 旧句柄仍指向原文件）；旧 .1 归档被删属于回滚代价，但新写入不能被丢进已关闭路径。
func TestReopenRenameFailureRollsBack(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.log")
	w, err := Open(path, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.Write([]byte("123456")); err != nil {
		t.Fatal(err)
	}
	orig := renameLog
	calls := 0
	renameLog = func(a, b string) error {
		calls++
		if calls == 1 {
			return errors.New("rename 被拒")
		}
		return orig(a, b) // 回滚走 renameLog：第二次调用要让它成功
	}
	defer func() { renameLog = orig }()
	if _, err := w.Write([]byte("abcd")); err == nil {
		t.Fatal("reopen rename 失败应当报错")
	}
	// 回滚后：path 仍在（旧内容），没有 .1、没有 .new 临时文件
	if b, err := os.ReadFile(path); err != nil || string(b) != "123456" {
		t.Fatalf("rename 失败后 path 应保持原样: %q %v", b, err)
	}
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("rename 失败后不该留下 .1: %v", err)
	}
	if m, err := filepath.Glob(path + ".new-*"); err != nil {
		t.Fatal(err)
	} else if len(m) != 0 {
		t.Fatalf("rename 失败后不该遗留临时文件: %v", m)
	}
	renameLog = orig
	if n, err := w.Write([]byte("abcd")); err != nil || n != 4 {
		t.Fatalf("恢复后写入应成功: n=%d err=%v", n, err)
	}
}

// TestReopenFailureKeepsWriterUsable rotate/chmod 失败后 Writer 仍可写（不能停在 ErrClosed），
// 且失败时旧句柄仍在原文件（不能已经改名为 .1），恢复后能再次触发轮转成功。
func TestReopenFailureKeepsWriterUsable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.log")
	w, err := Open(path, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := w.Write([]byte("123456")); err != nil {
		t.Fatal(err)
	}
	orig := chmodLog
	chmodLog = func(string, os.FileMode) error { return errors.New("chmod 被拒") }
	defer func() { chmodLog = orig }()
	// 这一笔会顶过上限 → 触发 reopen → chmod 失败
	if _, err := w.Write([]byte("abc")); err == nil {
		t.Fatal("轮转失败应当报错")
	}
	// 失败时目录状态未被破坏：不该留下 .1 / .new，旧内容仍在 path
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Fatalf("轮转失败时不该留下 .1: %v", err)
	}
	if m, err := filepath.Glob(path + ".new-*"); err != nil {
		t.Fatal(err)
	} else if len(m) != 0 {
		t.Fatalf("轮转失败时不该留下 .new-* 临时文件: %v", m)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "123456" {
		t.Fatalf("轮转失败后原日志文件应保持原样: %q %v", b, err)
	}
	chmodLog = orig
	// 恢复后：6+4=10>8 再次触发 reopen（这次成功），写完 4 字节
	n, err := w.Write([]byte("abcd"))
	if err != nil || n != 4 {
		t.Fatalf("恢复后写入应触发 reopen 成功并写完 4 字节: n=%d err=%v", n, err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path + ".1"); err != nil || string(b) != "123456" {
		t.Fatalf(".1 应是轮转归档（旧 6 字节）: %q %v", b, err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "abcd" {
		t.Fatalf("新文件应只含轮转后写入的 abcd: %q %v", b, err)
	}
}
