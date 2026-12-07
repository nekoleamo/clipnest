// Package snippet 是片段模板的占位符替换。
//
// 规则（已拍板，别再改口径）：
//   - 只在**粘贴/复制**时替换；库里存的永远是模板原文，列表与预览显示的也是原文；
//   - 认识的变量只有三个：{date}=YYYY-MM-DD、{time}=HH:MM、{datetime}=两者用空格拼；
//   - {{ 是转义，输出一个字面 {（所以 {{date}} 会输出 {date}，不会再被二次替换）；
//   - 不认识的 {xxx} 原样保留、不报错——代码片段里带花括号是常事，宁可不动也不能改坏；
//   - `${...}`（shell / JS / 模板字符串里的插值）整体跳过，不当占位符。
package snippet

import (
	"strings"
	"time"
)

// Expand 把模板里的占位符替换成 now 对应的值。
//
// 扫描是一遍过：遇到 {{ 就吐一个 {，遇到 {name} 认识就替换、不认识就原样吐回去，
// 所以 {{date}} 不会被替换成日期（转义优先）。
func Expand(tpl string, now time.Time) string {
	if !strings.Contains(tpl, "{") {
		return tpl // 绝大多数模板没有占位符，别为它们建 builder
	}
	var b strings.Builder
	b.Grow(len(tpl) + 8)
	for i := 0; i < len(tpl); {
		c := tpl[i]
		if c != '{' {
			b.WriteByte(c)
			i++
			continue
		}
		// ${...} 是 shell / JS 的插值：整段不动（代码片段的常见写法）
		if i > 0 && tpl[i-1] == '$' {
			b.WriteByte('{')
			i++
			continue
		}
		// {{ —— 转义。顺带把 {{name}} 这种「想原样写一个 {name}」的收尾也吃掉：
		// 只认裸名字（字母数字下划线），所以 JSON 的 {"a":1} 与 {{a:1}} 都不会被误伤。
		if i+1 < len(tpl) && tpl[i+1] == '{' {
			if name, n, ok := escapedName(tpl[i+2:]); ok {
				b.WriteByte('{')
				b.WriteString(name)
				b.WriteByte('}')
				i += 2 + n
				continue
			}
			b.WriteByte('{')
			i += 2
			continue
		}
		end := strings.IndexByte(tpl[i:], '}')
		if end < 0 {
			b.WriteString(tpl[i:]) // 没有闭合：原样吐出去
			break
		}
		name := tpl[i+1 : i+end]
		if val, ok := value(name, now); ok {
			b.WriteString(val)
		} else {
			b.WriteString(tpl[i : i+end+1]) // 不认识：原样
		}
		i += end + 1
	}
	return b.String()
}

// escapedName 匹配 {{ 后面紧跟的「裸名字 + }}」，返回名字与被吃掉的字节数。
//
// 只认 [A-Za-z_][A-Za-z0-9_]*：这样 {{date}} 会整段被当成「写出 {date}」，
// 而 JSON（{"a":1}）与 {{a:1}} 这类带标点的写法仍然只走单纯的 {{ 转义。
func escapedName(s string) (string, int, bool) {
	if s == "" || !isNameStart(s[0]) {
		return "", 0, false
	}
	for i := 1; i < len(s); i++ {
		if isNameByte(s[i]) {
			continue
		}
		if s[i] == '}' && i+1 < len(s) && s[i+1] == '}' {
			return s[:i], i + 2, true
		}
		return "", 0, false
	}
	return "", 0, false
}

func isNameStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isNameByte(c byte) bool {
	return isNameStart(c) || (c >= '0' && c <= '9')
}

// value 是认识的那三个变量。
func value(name string, now time.Time) (string, bool) {
	switch name {
	case "date":
		return now.Format("2006-01-02"), true
	case "time":
		return now.Format("15:04"), true
	case "datetime":
		return now.Format("2006-01-02") + " " + now.Format("15:04"), true
	}
	return "", false
}

// Template 判断一段文本里有没有可替换的占位符（编辑器里给提示用）。
func Template(body string) bool {
	return Expand(body, time.Time{}) != body
}

// Vars 是给界面用的一行说明。
const Vars = "{date} 日期 · {time} 时间 · {datetime} 日期+时间 · {{ 输出一个字面“{”；不认识的 {xxx} 原样保留"
