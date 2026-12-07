package snippet

import (
	"testing"
	"time"
)

// TestSnippetPlaceholder 三个变量、转义、未识别原样、代码片段不被改坏。
func TestSnippetPlaceholder(t *testing.T) {
	now := time.Date(2026, 12, 7, 9, 5, 0, 0, time.Local)
	cases := []struct{ in, want string }{
		{"今天 {date}", "今天 2026-12-07"},
		{"{time} 开会", "09:05 开会"},
		{"{datetime}", "2026-12-07 09:05"},
		{"{date} {time}", "2026-12-07 09:05"},
		// {{ 是转义：输出字面 {，且里面的变量不再替换
		{"{{date}}", "{date}"},
		{"{{ 起始", "{ 起始"},
		{"{{{date}", "{2026-12-07"}, // {{ -> { 、然后 {date} 替换
		// 不认识的原样保留
		{"{name} 你好", "{name} 你好"},
		{"{ }", "{ }"},
		// 没闭合的大括号原样
		{"{date", "{date"},
		{"a{", "a{"},
		// 含花括号的代码片段原样粘贴
		{"function f() { return 1; }", "function f() { return 1; }"},
		{"if x { y } else { z }", "if x { y } else { z }"},
		{`{"key": "value"}`, `{"key": "value"}`},
		{"${DATE} ${date}", "${DATE} ${date}"}, // JS 模板字符串不会被误伤
		{"", ""},
	}
	for _, c := range cases {
		if got := Expand(c.in, now); got != c.want {
			t.Fatalf("Expand(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestTemplateDetectsPlaceholder 编辑器提示用：有可替换的占位符才算模板。
func TestTemplateDetectsPlaceholder(t *testing.T) {
	if !Template("会议时间 {time}") {
		t.Fatal("应当认出占位符")
	}
	if Template("function f() { return 1; }") {
		t.Fatal("纯代码片段不该被当成模板")
	}
}
