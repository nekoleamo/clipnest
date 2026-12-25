// 端点选择：局域网优先，不通就走 Tailscale 备用地址。
//
// NAS 同时有局域网地址和 Tailscale 地址（MagicDNS 名或 100.x IP）。出门在外局域网
// 不通，直连会卡满一个 HTTP 超时；这里先做 1 秒级 TCP 探测，探到谁用谁，结果缓存
// 5 分钟，避免每轮都多花探测时间。
package sync

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 探测与缓存参数。
const (
	ProbeTimeout    = 1200 * time.Millisecond
	endpointTTL     = 5 * time.Minute
	EndpointLAN     = "局域网"
	EndpointTailnet = "Tailscale"
)

// Endpoint 是选中的同步入口。
type Endpoint struct {
	Label string // 局域网 / Tailscale / 本地目录
	URL   string
}

// String 给日志与状态行用：地址里的口令必须剥掉——它会被写进 clipnest.log，
// 也会出现在底栏状态里（`SYNC ok via=…`），排查时整份日志都要外发。
func (e Endpoint) String() string { return e.Label + " " + redactURL(e.URL) }

// endpoints 把后端配置里的地址展开成候选列表（主地址在前）。
func endpoints(b Backend) []Endpoint {
	out := make([]Endpoint, 0, 2)
	if b.URL != "" {
		out = append(out, Endpoint{Label: EndpointLAN, URL: b.URL})
	}
	if b.FallbackURL != "" {
		out = append(out, Endpoint{Label: EndpointTailnet, URL: b.FallbackURL})
	}
	return out
}

// redactedURLPlaceholder 是「判不出口令边界」时的替代串：宁可少一行诊断信息，
// 也不能把可能含口令的原文返回出去。
const redactedURLPlaceholder = "<地址含口令，已隐去>"

// stripUserinfo 把地址里的 userinfo（`user:pass@`）剥掉，顺手把凭据取出来。
//
// 解析失败时**退化成字符串裁剪**而不是原样返回：这个函数唯一的职责就是别让口令漏出去，
// 「解析不了就当没事」正是 fail-open——地址里多一个空格会让 url.Parse 失败，口令照样被打印。
// 注意 fail-closed 的判断**不看 err**：无协议头的写法会被解析成 opaque URL（err == nil），
// 同样是判不准的情况。
//
// certain 为 false 表示「看得出有 `@`，但判不准它是不是 userinfo」（例如口令里带 `/`
// 的无协议写法）：此时 clean 是占位串，**不能**当可信地址用。
func stripUserinfo(raw string) (clean, user, password string, certain bool) {
	s := strings.TrimSpace(raw)
	u, err := url.Parse(s)
	if err == nil && u.User != nil {
		// 口令里同时含 `@` 与 `/` 时（`https://alice:p@ss/w@rd@nas:5005/dav`），Go 按第一个 `/`
		// 把 authority 截断：userinfo 被切成 `alice:p`、残余 `ss` 变成 host，口令尾巴就跟着
		// base 与日志出去了。userinfo 与 path/query/fragment 同时出现 `@` 说明边界可疑，fail-closed。
		// （用 EscapedPath：路径里编码过的 `%40` 不算。）
		if strings.ContainsRune(u.EscapedPath(), '@') || strings.ContainsRune(u.RawQuery, '@') ||
			strings.ContainsRune(u.Fragment, '@') {
			return redactedURLPlaceholder, "", "", false
		}
		user = u.User.Username()
		password, _ = u.User.Password()
		u.User = nil
		return u.String(), user, password, true
	}
	if err == nil && u.Host != "" {
		// 解析成功、host 合法、u.User == nil：按 RFC，这时 `@` 只可能落在 path 里
		// （`https://nas:5005/dav/files/me@corp.com`，Nextcloud 邮箱用户名端点很常见）。
		// 结构上不可能有口令，别把它当「判不准」拒掉。
		return raw, "", "", true
	}
	// 手工裁剪：userinfo 只可能在 authority 区（第一个 `/` 之前），以**最后一个** `@` 结尾
	// （口令里允许有 `@`）。没有 `://` 的写法（`user:pass@nas:5005/dav`）也一并处理。
	start := 0
	if i := strings.Index(s, "://"); i >= 0 {
		start = i + 3
	}
	end := len(s)
	if j := strings.IndexByte(s[start:], '/'); j >= 0 {
		end = start + j
	}
	if at := strings.LastIndexByte(s[:end], '@'); at >= start {
		// 批 3（2026-12-25）：手工裁剪分支（url.Parse 失败）把被切掉的 user:pass 段
		// 按第一个 ':' 拆出 user/password 一并返回，口令不再静默丢失；含空白/控制字符
		// → 边界不可信，返回 certain=false（CheckURLs 会报「@ 无法确定是否属于口令段」）。
		// 无 ':'（仅用户名）或 ':' 结尾（空口令）仍可判定：certain=true。
		cred := s[start:at]
		if cred == "" || strings.IndexFunc(cred, func(r rune) bool {
			return r == ' ' || r < 0x20 || r == 0x7f
		}) >= 0 {
			return redactedURLPlaceholder, "", "", false
		}
		if i := strings.IndexByte(cred, ':'); i >= 0 {
			return s[:start] + s[at+1:], cred[:i], cred[i+1:], true
		}
		return s[:start] + s[at+1:], cred, "", true
	}
	// authority 区没找到 `@`，但整串还有：边界判不出来（见 certain 的说明）。
	// 这里**不看 err**：`alice:abcd/efgh=@nas:5005/dav` 这种无协议写法会被解析成
	// opaque URL（err == nil、u.User == nil），照样是判不准的情况。
	if strings.ContainsRune(s[start:], '@') {
		return redactedURLPlaceholder, "", "", false
	}
	return raw, "", "", true
}

// atHint 给出「哪一处 `@` 判不清」的安全提示：只报出现次数与字符位置，绝不贴地址本身
// （地址里可能就含口令）。用它替代只贴占位串——用户至少知道去哪个配置框、盯着哪个字符改。
func atHint(raw string) string {
	s := strings.TrimSpace(raw)
	var pos []string
	n := 0
	for _, r := range s { // 按 rune 数：地址里常有中文路径，按字节报用户数不对
		n++
		if r == '@' {
			pos = append(pos, strconv.Itoa(n))
		}
	}
	if len(pos) == 0 {
		return fmt.Sprintf("地址共 %d 字符", n)
	}
	return fmt.Sprintf("`@` 出现 %d 次（第 %s 个字符），地址共 %d 字符", len(pos), strings.Join(pos, "、"), n)
}

// redactURL 把地址里的 userinfo（口令）剥掉再打日志/上界面。
//
// WebDAV 地址允许写成 https://user:pass@nas:5005/dav：原样写进 clipnest.log
// 就是口令长期明文落盘，而排查习惯恰恰是「把 clipnest.log 发给开发者」。
func redactURL(raw string) string {
	clean, _, _, _ := stripUserinfo(raw)
	return clean
}

// hostPort 从 URL 取可拨号地址（补默认端口）。
func hostPort(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		// 不能把 *url.Error 原样往上抛：它的文本里带着整条 URL（含口令），
		// 而这条错误一路会被 %v 打进 clipnest.log。
		return "", fmt.Errorf("地址格式不对：%s", redactURL(raw))
	}
	host := u.Hostname()
	if host == "" {
		return "", fmt.Errorf("地址里没有主机名：%s", redactURL(raw))
	}
	if port := u.Port(); port != "" {
		return net.JoinHostPort(host, port), nil
	}
	switch u.Scheme {
	case "https":
		return net.JoinHostPort(host, "443"), nil
	case "http":
		return net.JoinHostPort(host, "80"), nil
	}
	return "", fmt.Errorf("认不出协议：%s", redactURL(raw))
}

// Reachable 用 TCP 拨一次，判断地址是否活着（1.2 秒超时）。
//
// 不做 WebDAV 认证：端口能连上就说明这条链路通，认证由真正的同步去谈。
func Reachable(raw string, timeout time.Duration) bool {
	return probeAddr(raw, timeout) == nil
}

// probeAddr 是带原因的探测：连不上时把 systemd 式的原因（refused / timeout / no route）
// 一起带出来——用户报「NAS 连不上」时，日志里只有一句「不通」是查不出问题的。
func probeAddr(raw string, timeout time.Duration) error {
	addr, err := hostPort(raw)
	if err != nil {
		return err
	}
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return fmt.Errorf("%s: %w", addr, err)
	}
	_ = conn.Close()
	return nil
}

// 端点缓存：同一组候选地址 5 分钟内不重复探测。
var (
	endpointMu    sync.Mutex
	endpointCache = map[string]cachedEndpoint{}
)

type cachedEndpoint struct {
	ep    Endpoint
	until time.Time
}

// ResetEndpointCache 清掉缓存（测试与「手动立即同步」用）。
func ResetEndpointCache() {
	endpointMu.Lock()
	endpointCache = map[string]cachedEndpoint{}
	endpointMu.Unlock()
}

// ResolveEndpoint 选一个可用入口：缓存的优先，其次主地址，最后备用地址。
//
// 全都不通时返回错误，错误里带两个地址，方便直接贴进设置窗排查。
func ResolveEndpoint(b Backend, probe time.Duration) (Endpoint, error) {
	candidates := endpoints(b)
	if len(candidates) == 0 {
		return Endpoint{}, fmt.Errorf("没有填同步地址")
	}
	if len(candidates) == 1 {
		// 只有一个地址就没有「切换」可言，直接用它（失败让同步自己报错）。
		return candidates[0], nil
	}
	// 缓存键也走净化后的地址：口令没必要以明文长住在内存里的 map 键上
	key := redactURL(candidates[0].URL) + "\x00" + redactURL(candidates[1].URL)

	endpointMu.Lock()
	if c, ok := endpointCache[key]; ok && time.Now().Before(c.until) {
		endpointMu.Unlock()
		return c.ep, nil
	}
	endpointMu.Unlock()

	for _, cand := range candidates {
		if err := probeAddr(cand.URL, probe); err != nil {
			Logf("SYNC endpoint down: %s（%v）", redactURL(cand.URL), err)
			continue
		}
		endpointMu.Lock()
		endpointCache[key] = cachedEndpoint{ep: cand, until: time.Now().Add(endpointTTL)}
		endpointMu.Unlock()
		return cand, nil
	}
	return Endpoint{}, fmt.Errorf("%s 和 %s 都连不上（局域网与 Tailscale 都不通）",
		redactURL(candidates[0].URL), redactURL(candidates[1].URL))
}

// ForgetEndpoint 在同步失败时清掉缓存，下一轮重新探测。
func ForgetEndpoint(b Backend) {
	candidates := endpoints(b)
	if len(candidates) < 2 {
		return
	}
	key := redactURL(candidates[0].URL) + "\x00" + redactURL(candidates[1].URL)
	endpointMu.Lock()
	delete(endpointCache, key)
	endpointMu.Unlock()
}
