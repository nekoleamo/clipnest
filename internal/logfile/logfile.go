// Package logfile 是带轮转的日志文件写入器：写到上限就把当前文件改名成 .1 再重开。
//
// 剪贴板管理器是常驻进程，一跑好几天；只在启动时查一次大小不够用。
package logfile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"clipnest/internal/paths"
)

// Writer 是轮转日志写入器（并发安全）。
type Writer struct {
	mu   sync.Mutex
	path string
	max  int64
	f    *os.File
	size int64
}

// Open 打开（或新建）path 的日志文件；已超过 max 就先轮转一次。
func Open(path string, max int64) (*Writer, error) {
	w := &Writer{path: path, max: max}
	// 只负责「目录不存在时建出来」（新建按 0700）。**不改已存在目录的权限**：
	// 这是个通用写入器，调用方完全可能指向 /tmp 或用户选的导出目录，
	// 那是别人的目录；数据根的收紧由 paths.Ensure / DirMode 那一条链路负责。
	if err := os.MkdirAll(filepath.Dir(path), paths.DirMode); err != nil {
		return nil, err
	}
	if st, err := os.Stat(path); err == nil && st.Size() > max {
		if err := rotate(path); err != nil {
			return nil, err
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("检查日志文件 %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, fileMode)
	if err != nil {
		return nil, err
	}
	// OpenFile 的 mode 只在新建时生效：已装机的 0644 文件不会自动收紧，补一次 chmod。
	// 日志里会出现主机名、共享路径、设备名与用户文本，不该让本机别的账号读到。
	// 收紧失败不能吞（与 db.tightenFiles 同口径）：权限没收进去等于裸着。
	if err := chmodLog(f.Name(), fileMode); err != nil {
		f.Close()
		return nil, fmt.Errorf("收紧日志权限 %s: %w", path, err)
	}
	// 升级前留下的 .1 要等下次轮转（2MB）才会碰到，里面装着更早的搜索词/口令段：
	// 打开时顺手收紧一次，别让它一直裸着。
	if fi, err := os.Stat(path + ".1"); err == nil && fi.Mode().Perm()&0o077 != 0 {
		if err := chmodLog(path+".1", fileMode); err != nil {
			f.Close()
			return nil, fmt.Errorf("收紧日志权限 %s.1: %w", path, err)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		f.Close()
		return nil, fmt.Errorf("检查日志文件 %s.1: %w", path, err)
	}
	w.f = f
	if st, err := f.Stat(); err == nil {
		w.size = st.Size()
	}
	return w, nil
}

// Write 实现 io.Writer；这一笔会把文件顶过上限就先轮转。
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return 0, os.ErrClosed
	}
	if w.max > 0 && w.size+int64(len(p)) > w.max {
		if err := w.reopen(); err != nil {
			return 0, err
		}
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

// Close 关掉文件。
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

// reopen 轮转并重开（调用方持锁）。
//
// 三步原子换入：先在随机临时名（CreateTemp 的 path.new-*）+chmod，再 rotate 把 path 改成 .1，
// 最后 rename 临时名到 path。任一步失败时旧句柄仍在原文件（降级继续追加）且目录状态未被破坏——
// 先 rotate 再 OpenFile 的旧做法会在 chmod 失败时把旧 inode 留在 .1，降级写入全进归档、
// 下次轮转还会被 Remove(.1) 连同历史一起删掉。
func (w *Writer) reopen() error {
	old := w.f
	// 随机后缀临时名（0600，CreateTemp 自带）+ rename：防预置同名/符号链接被 O_TRUNC 截断
	f, err := os.CreateTemp(filepath.Dir(w.path), filepath.Base(w.path)+".new-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := chmodLog(tmp, fileMode); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("收紧日志权限 %s（临时文件）: %w", tmp, err)
	}
	if err := rotate(w.path); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := renameLog(tmp, w.path); err != nil {
		// rotate 已把旧 path 挪成 .1：回滚改名，否则 path 消失、旧句柄指向归档
		if rerr := renameLog(w.path+".1", w.path); rerr != nil {
			err = errors.Join(err, fmt.Errorf("回滚 %s.1: %w", w.path, rerr))
		}
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	w.f = f
	if old != nil {
		_ = old.Close()
	}
	w.size = 0
	return nil
}

// rotate 把当前文件挪成 .1（旧的 .1 直接丢弃，只留一份历史）。
//
// rename 会连权限一起继承：老文件的 0644 会跟着变成 clipnest.log.1，所以这里补一次 chmod。
func rotate(path string) error {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("检查日志文件 %s: %w", path, err)
	}
	old := path + ".1"
	if err := os.Remove(old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("清理旧日志 %s: %w", old, err)
	}
	if err := os.Rename(path, old); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("轮转日志 %s: %w", path, err)
	}
	if err := chmodLog(old, fileMode); err != nil {
		// 改回去名保持 path 原状：否则调用方降级继续写会写进归档，旧句柄还指着 .1
		_ = os.Rename(old, path)
		return fmt.Errorf("收紧日志权限 %s: %w", old, err)
	}
	return nil
}

// chmodLog / renameLog 便于测试注入失败（默认 os.Chmod / os.Rename）。
var chmodLog = os.Chmod
var renameLog = os.Rename

// fileMode 是日志文件权限：0600，与 settings.json / sync.json 等其余持久化保持一致。
const fileMode os.FileMode = 0o600

// Clip 把外部可控的字符串截短再进日志。
//
// 这类字符串可能来自同步包或备份（单包上限 64MB），直接 %q 能写出几十 MB 的单行日志，
// 把轮转里的历史冲掉；截断按 rune 退到边界，别切出半个汉字。
// 控制字符先转可见转义（\n/\r/\t/\xNN）：同步包里的换行能把一条日志伪造成两条。
func Clip(s string, max int) string {
	s = sanitizeControl(s)
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return fmt.Sprintf("%s…（共 %d 字节）", s[:cut], len(s))
}

// sanitizeControl 把控制字符转成可见的转义串（日志单行纪律）。
// isLogControl 单行纪律覆盖的范围：C0、DEL、C1（0x80~0x9f）与 Unicode 行分隔符 U+2028/U+2029。
func isLogControl(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || r == 0x2028 || r == 0x2029
}

func sanitizeControl(s string) string {
	needs := false
	for _, r := range s {
		if isLogControl(r) {
			needs = true
			break
		}
	}
	if !needs {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for _, r := range s {
		switch r {
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if isLogControl(r) {
				if r <= 0xff {
					fmt.Fprintf(&b, `\x%02x`, r)
				} else {
					fmt.Fprintf(&b, `\u%04x`, r)
				}
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// String 方便日志里报自己（测试用）。
func (w *Writer) String() string {
	return fmt.Sprintf("logfile(%s max=%d)", w.path, w.max)
}
