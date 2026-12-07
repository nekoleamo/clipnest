#!/usr/bin/env bash
# site-check：官网的几条结构性硬要求（2026-12-07 审查里踩过的坑，别再犯）。
#
#   sh tools/site-check.sh
#
# 查什么：
#   1. 每页恰好一个 <main>（不然「跳到主内容」不可用，WCAG 2.4.1）
#   2. 标题不跳级（h2 → h4 会让大纲断掉，WCAG 1.3.1）
#   3. 页脚栏目标题是 h3（跟着 <main> 之后的层级走）
#   4. CSS 里 .hero h1 用语言分支的字号令牌（英文页不能套中文那一档）
set -u
cd "$(dirname "$0")/.." || exit 1
python3 - <<'PY'
import re, sys

fail = []

def check_page(path):
    html = open(path, encoding='utf-8').read()
    if html.count('<main') != 1:
        fail.append(f"{path}: <main> 应当恰好一个，实际 {html.count('<main')}")
    # 标题层级：按出现顺序检查不跳级
    levels = [int(m) for m in re.findall(r'<h([1-6])[ >]', html)]
    prev = None
    for lv in levels:
        if prev is not None and lv > prev + 1:
            fail.append(f"{path}: 标题从 h{prev} 跳到 h{lv}")
            break
        prev = lv
    if '<h4' in html:
        fail.append(f"{path}: 还在用 h4（页脚栏目标题应当是 h3）")
    # <main> 要在 <footer> 之前收尾：粗查一下结构
    end_main = html.find('</main>')
    foot = html.find('<footer')
    if end_main == -1:
        fail.append(f"{path}: 有 <main> 但没有 </main>")
    elif foot == -1:
        fail.append(f"{path}: 没找到 <footer>")
    elif end_main > foot:
        fail.append(f"{path}: </main> 出现在 <footer> 之后")

for p in ('site/index.html', 'site/en/index.html'):
    check_page(p)

css = open('site/style.css', encoding='utf-8').read()
if not re.search(r'\.hero h1 \{[^}]*font-size: var\(--text-hero\)', css, re.S):
    fail.append("site/style.css: .hero h1 应当用 var(--text-hero)（按语言换档）")
en_blocks = re.findall(r'html\[lang="en"\]\s*\{([^}]*)\}', css)
if not any('--text-hero:' in b for b in en_blocks):
    fail.append('site/style.css: 缺 html[lang="en"] { --text-hero: … } 分支（英文页不能套中文那一档）')

if fail:
    print("❌ 官网结构检查没通过：")
    for f in fail:
        print("  -", f)
    sys.exit(1)
print("✅ 官网结构检查通过（main 地标 / 标题不跳级 / 页脚 h3 / h1 语言分支）")
PY