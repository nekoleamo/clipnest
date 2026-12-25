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
# 英文档必须真的给了 px 值（只看「有没有 --text-hero:」太弱：写成 var(--text-hero) 自指也能过）
def rule_bodies(text, selector):
    """按大括号配平取出某个选择器后面每一处规则体（正则取不到嵌套，也分不清是根还是 en）。

    选择器与 `{` 之间允许空白与换行（`:root{` 这种压缩写法也要认），但**只能**跟 `{`：
    `html[lang="en"] .hero-split {` 是后代选择器，不能当成 `html[lang="en"]` 自己的规则。
    """
    sel = selector.rstrip('{').rstrip()
    out, i = [], 0
    while True:
        i = text.find(sel, i)
        if i == -1:
            return out
        j = i + len(sel)
        while j < len(text) and text[j] in ' \t\r\n':
            j += 1
        if j >= len(text) or text[j] != '{':
            i += len(sel)
            continue
        depth = 0
        for k in range(j, len(text)):
            if text[k] == '{':
                depth += 1
            elif text[k] == '}':
                depth -= 1
                if depth == 0:
                    out.append(text[j + 1:k])
                    i = k + 1
                    break
        else:
            return out

# 根级（媒体查询之外）也要有英文档：手机上的档位单独检查下面那条
def strip_media(text):
    out, cursor = [], 0
    while True:
        i = text.find('@media', cursor)
        if i == -1:
            out.append(text[cursor:])
            return ''.join(out)
        out.append(text[cursor:i])
        k = text.find('{', i)
        if k == -1:
            # 注释里提到 @media 但没有花括号：cursor 不能倒退，否则 find 永远命中同一处
            out.append(text[i:])
            return ''.join(out)
        depth = 0
        while k < len(text):
            if text[k] == '{':
                depth += 1
            elif text[k] == '}':
                depth -= 1
                if depth == 0:
                    break
            k += 1
        cursor = k + 1

def hero_px(text, selector):
    """取某选择器规则里的 --text-hero 像素值；同层写多条时**后写的赢**（层叠）。"""
    val = None
    for b in rule_bodies(text, selector):
        m = re.search(r'--text-hero:\s*(\d+)px', b)
        if m:
            val = int(m.group(1))
    return val

def check_hero(blocks, where):
    """英文档必须有 px 值，且**不能与中文档同值**——同值就是「英文页套中文那一档」的回归。"""
    en = zh = None
    for b in blocks:
        v = hero_px(b, 'html[lang="en"] {')
        if v is not None:
            en = v
        v = hero_px(b, ':root {')
        if v is not None:
            zh = v
    if en is None:
        fail.append(f'site/style.css: {where}缺 html[lang="en"] {{ --text-hero: <数值>px }}（英文页会套中文那一档）')
    elif zh is None:
        # 取不到中文档时「同值比较」会变成空操作：这本身就是错，别静默放过
        fail.append(f'site/style.css: {where}取不到中文档 --text-hero 的 px 值（:root 那条写坏了？）')
    elif en == zh:
        fail.append(f'site/style.css: {where}英文档 --text-hero 与中文同为 {zh}px（英文页套了中文那一档）')

check_hero([strip_media(css)], '媒体查询之外')

# 窄屏也要有英文档，否则手机上英文标题会用中文尺寸
def blocks_after(text, marker):
    """取某个断点（marker）后面**所有**规则体：同断点可以写好几处，层叠后写的才生效。

    匹配对空白容错（与 rule_bodies 同口径）：`@media(max-width:880px)` 这类写法
    （无空格、换行）与标准写法等价，字面匹配会漏掉真正生效的规则。"""
    out, cursor = [], 0
    pat = re.compile(re.escape(marker).replace('\\ ', r'\s*'))
    while True:
        m = pat.search(text, cursor)
        if m is None:
            return out
        i = m.end()
        j = text.find('{', i)
        if j == -1:
            return out
        depth = 0
        for k in range(j, len(text)):
            if text[k] == '{':
                depth += 1
            elif text[k] == '}':
                depth -= 1
                if depth == 0:
                    out.append(text[j + 1:k])
                    cursor = k + 1
                    break
        else:
            return out

for mq in ('@media (max-width: 880px)', '@media (max-width: 480px)'):
    blocks = blocks_after(css, mq)
    if not blocks:
        fail.append(f'site/style.css: 缺 {mq} 断点')
        continue
    check_hero(blocks, f'{mq} 里')

if fail:
    print("❌ 官网结构检查没通过：")
    for f in fail:
        print("  -", f)
    sys.exit(1)
print("✅ 官网结构检查通过（main 地标 / 标题不跳级 / 页脚 h3 / h1 语言分支）")
PY