package paths

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLayoutIsInsideRoot(t *testing.T) {
	p := FromRoot("/tmp/x")
	checks := map[string]string{
		p.DB():              "/tmp/x/clipnest.db",
		p.Settings():        "/tmp/x/settings.json",
		p.SyncConfig():      "/tmp/x/sync.json",
		p.BackupsDir():      "/tmp/x/backups",
		p.Backup("a.cnbak"): "/tmp/x/backups/a.cnbak",
	}
	for got, want := range checks {
		if got != want {
			t.Fatalf("得 %q，期望 %q", got, want)
		}
	}
	hash := strings.Repeat("ab", 32)
	if got, want := p.ImageOrigin(hash), "/tmp/x/images/origin/ab/"+hash+".png"; got != want {
		t.Fatalf("原图路径 %q", got)
	}
	if got, want := p.ImageThumbnail(hash), "/tmp/x/images/thumbnails/ab/"+hash+".png"; got != want {
		t.Fatalf("缩略图路径 %q", got)
	}
	if imageName("cd") != "cd.png" {
		t.Fatalf("imageName=%q", imageName("cd"))
	}
}

func TestEnsureCreatesAllDirsAndIsIdempotent(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	p := FromRoot(root)
	if _, err := os.Stat(root); err == nil {
		t.Fatal("还没建就存在")
	}
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{
		root,
		filepath.Join(root, "images", "origin"),
		filepath.Join(root, "images", "thumbnails"),
		filepath.Join(root, "backups"),
	} {
		fi, err := os.Stat(dir)
		if err != nil || !fi.IsDir() {
			t.Fatalf("缺目录 %s", dir)
		}
		if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("目录 %s 权限 %o，应当 0700（里面是整份剪贴板历史）", dir, perm)
		}
	}

	hash := strings.Repeat("ff", 32)
	origin, thumb, err := p.EnsureImageDirs(hash)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{origin, thumb} {
		if fi, err := os.Stat(filepath.Dir(f)); err != nil || !fi.IsDir() {
			t.Fatalf("分片目录没建：%s", f)
		}
	}
	if !strings.Contains(origin, filepath.Join("images", "origin", "ff")) {
		t.Fatalf("分片目录不对：%s", origin)
	}
}

func TestImageNameAcceptsOddHashes(t *testing.T) {
	p := FromRoot("/tmp/y")
	// 不足 2 字符退到 00 分片，不 panic
	if !strings.HasSuffix(p.ImageOrigin("a"), filepath.Join("origin", "00", "a.png")) {
		t.Fatalf("得 %q", p.ImageOrigin("a"))
	}
	if !strings.HasSuffix(p.ImageOrigin(""), filepath.Join("origin", "00", ".png")) {
		t.Fatalf("得 %q", p.ImageOrigin(""))
	}
}

func TestPlatformRootFollowsEachOS(t *testing.T) {
	home := "/Users/me"
	appdata := `C:\Users\me\AppData\Roaming`
	xdg := "/home/me/.local/share"

	if got, want := platformRoot("darwin", "", "/x", home), filepath.Join("/Users/me", "Library", "Application Support", AppDirName); got != want {
		t.Fatalf("macOS 得 %q", got)
	}
	if got, want := platformRoot("windows", appdata, "", home), filepath.Join(appdata, AppDirName); got != want {
		t.Fatalf("Windows 得 %q", got)
	}
	if got, want := platformRoot("linux", "", xdg, home), filepath.Join(xdg, AppDirName); got != want {
		t.Fatalf("Linux 得 %q", got)
	}
	// 什么都没有也别 panic
	if !strings.HasSuffix(platformRoot("linux", "", "", ""), AppDirName) {
		t.Fatal("兜底路径不对")
	}
}

func TestPlatformMatchesThisOS(t *testing.T) {
	p := Platform()
	if !strings.HasSuffix(p.Root(), AppDirName) {
		t.Fatalf("根目录 %q", p.Root())
	}
}

// TestImagePathsNeverEscapeRoot 图片路径不因外来 content 跳出数据根目录。
// items.content 会经同步合并与备份导入写进来（`../../etc/passwd` 这种），拼路径前必须净化。
func TestImagePathsNeverEscapeRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	p := FromRoot(root)
	for _, evil := range []string{
		"../../etc/passwd",
		"/etc/passwd",
		"..\\..\\windows\\system32",
		"a/../../../../tmp/x",
		strings.Repeat("a", 500),
	} {
		for _, got := range []string{p.ImageOrigin(evil), p.ImageThumbnail(evil)} {
			if !strings.HasPrefix(got, p.ImagesDir()+string(filepath.Separator)) {
				t.Fatalf("content=%q 拼出了数据根目录之外：%s", evil, got)
			}
		}
	}
}

// TestValidImageHash 严格白名单：只有 6~64 位小写十六进制算合法。
func TestValidImageHash(t *testing.T) {
	ok := []string{strings.Repeat("a1", 32), "abcdef", "0123456789abcdef"}
	bad := []string{"", "abc", "../../etc/passwd", "ABCDEF0", "xyz123", strings.Repeat("a", 65)}
	for _, h := range ok {
		if !ValidImageHash(h) {
			t.Fatalf("应当合法：%q", h)
		}
	}
	for _, h := range bad {
		if ValidImageHash(h) {
			t.Fatalf("不该合法：%q", h)
		}
	}
	if hash, good := ImageHashOf("a1b2c3.png"); !good || hash != "a1b2c3" {
		t.Fatalf("ImageHashOf 取哈希失败：%q %v", hash, good)
	}
	if _, good := ImageHashOf("../../etc/passwd.png"); good {
		t.Fatal("路径穿越的文件名不该通过校验")
	}
}

// TestEnsureTightensExistingDirs 升级前建的 0755 目录要在启动时收紧到 0700：
// MkdirAll 不会改已存在目录的权限。
func TestEnsureTightensExistingDirs(t *testing.T) {
	root := filepath.Join(t.TempDir(), "root")
	if err := os.MkdirAll(filepath.Join(root, "images", "origin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	p := FromRoot(root)
	if err := p.Ensure(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{root, filepath.Join(root, "images", "origin")} {
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("%s 没被收紧：%o", dir, perm)
		}
	}
}
