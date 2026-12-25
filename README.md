# clipnest

macOS / Windows 剪贴板历史管理器。菜单栏（托盘）常驻，`⌘⇧V`（Windows `Ctrl+Shift+V`）唤出面板，回车粘贴。
历史可通过**自有 NAS**（WebDAV）端到端加密同步，不依赖第三方云。

纯 Go：UI 由 [mygo](https://github.com/egoist/mygo) v0.10.0 自绘，无 WebView、无 Node、无 cgo。

官网：<https://nekoleamo.github.io/clipnest/>（源文件在 `site/`，`sh tools/build-site.sh` 渲染到 `site/dist/`）。

## 能做什么

- **采集**：文本 / 富文本（HTML、RTF）/ 图片 / 文件；按内容哈希去重并统计使用次数
- **面板**：搜索（中文可搜、短词自动降级模糊匹配）、类型 / 分组 / 时间筛选、右栏预览、滚到底自动续页
- **粘贴**：`⏎` 粘贴、`⌘1-9` 直贴、`⌥⏎` 粘纯文本、双击行直接粘
- **整理**：置顶 / 收藏 / 备注 / 分组 / 敏感标记；`⌘` 点多选批量删除，删后 10 秒内可撤销
- **导出**：`⌘O` 或右键导出（文本存文件、文件条目复制到目录）、拖拽到 Finder / 资源管理器
- **同步**：WebDAV 增量同步 + 端到端加密（argon2id + chacha20poly1305），局域网与 Tailscale 双地址自动切换，采集后 1.2 秒实时推送
- **设置**：面板高度与位置、快捷键（点一下直接在键盘上按组合键录，不用打 accelerator 语法）、
  清理策略、同步与口令、分组、备份、开机自启；「清空全部历史」要输入确认词，且清空前自动导一份加密备份
- **图片文字（可选，macOS）**：设置里打开「识别图片里的文字」，截图里的字能被搜到、能单独复制；
  识别在后台串行跑，结果只留在本机（不参与同步）；标成敏感的条目不识别
- **片段库**：面板顶部「历史 / 片段」切换；把常粘的那几句话存成模板，`⏎` 粘贴、`⌘C` 复制。
  模板里可以写 `{date}`（2026-12-07）、`{time}`（09:05）、`{datetime}`（两者），**只在粘贴/复制那一刻替换**，
  库里存的永远是模板原文；`{{` 输出一个字面 `{`，`${...}` 与不认识的 `{xxx}` 原样保留，代码片段不会被改坏
- **其他**：加密备份导入导出、暂停记录、运行期日志轮转、检查更新（Gitee / GitHub / 自动 / 自定义源，只查不装）、开机自启

## 安装

> 国内网络直接用下面的 Gitee 镜像（国内快得多；脚本的 `auto` 选源也是先 Gitee）。GitHub 的发行版资产域在国内常常
> 「API 能探到、真下载断」，那是卡十几秒后失败的主要原因。

| 平台 | 方式 | 命令 |
| --- | --- | --- |
| macOS | Homebrew | `brew tap nekoleamo/clipnest && brew trust --tap nekoleamo/clipnest && brew install --cask clipnest` |
| macOS | 一键脚本 | `curl -fsSL https://github.com/nekoleamo/clipnest/releases/latest/download/install.sh \| sh` |
| Windows | Scoop | `scoop bucket add clipnest https://github.com/nekoleamo/scoop-clipnest && scoop install clipnest` |
| Windows | 一键脚本 | `irm https://github.com/nekoleamo/clipnest/releases/latest/download/install.ps1 \| iex` |

Gitee 镜像（国内推荐）：

```bash
brew tap null_593_5354/clipnest https://gitee.com/null_593_5354/homebrew-clipnest
curl -fsSL https://gitee.com/null_593_5354/clipnest/raw/main/install.sh | sh
scoop bucket add clipnest https://gitee.com/null_593_5354/scoop-clipnest
irm https://gitee.com/null_593_5354/clipnest/raw/main/install.ps1 | iex
```

未签名、未公证：包管理器与 `curl`/`irm` 下载不带隔离标记，不会触发 Gatekeeper / SmartScreen；
只有用浏览器直接下 zip 才需要「右键 → 打开」或 `xattr -dr com.apple.quarantine`。
一键脚本会校验 `SHA256SUMS`，不符就中止、什么都不装。

## 两端同步怎么填（WebDAV + 端到端加密）

设置 → 同步，两台机器各填一次。**两个口令是两回事**，分别存进系统凭据：

| 填哪 | 存成 | 要求 |
| --- | --- | --- |
| WebDAV 用户名 / **WebDAV 账号口令** | `clipnest-webdav/<本机名称>`（Windows 凭据管理器 / macOS 钥匙串） | NAS 上那个账号的密码，各设备可以不同 |
| **加密口令** | `clipnest-sync/<本机名称>` | 端到端加密与 `.cnbak` 备份共用；**两台机器必须同一个字符串**，否则拉下来解不开 |

远端目录里长这样：每台机器**各写自己的包**，互不覆盖。

```
/data/clipnest/
├── mac-a-20261119T012345.678.json   ← Mac 每一轮增量一包（文件名带时刻）
├── mac-b-20261119T013012.101.json   ← Windows 同理
├── mac-a.json / mac-b.json          ← 1.3.2 及更早的旧格式（还能读，两台都升级后可手删）
└── blobs/ab/abcdef…png              ← 图片原图，按内容哈希命名，两台共用一份
```

- **本机名称必须两台不同**：包名按它区分，填成一样两台的包会撞名——本机把对方的包当自己的跳过，
  已吃到的水位也串成一份，同步直接失效（最常见的踩法是把一端的 `sync.json` 拷到另一端）。
- 改了本机名称 → 口令按新名字找，读不到旧的，重填一次即可。
- NAS 用自签证书时勾**「允许自签证书」**（等效 `InsecureSkipVerify`，局域网与备用地址一并生效）；
  不想降级就把 NAS 的根证书导进系统信任库，然后不勾。
- 口令只从设置窗改：Windows 凭据管理器 GUI 存的是 UTF-16，和 app 读的 UTF-8 字节不匹配。
- 增量包在本机保留 7 天（`sync.PackageKeepDays`）：对端离线期间该拿的包都还在，回来一次补全。
  超过 7 天且对端一直没上线的，那几包会被本机自己删掉 —— 剪贴板历史按一次性对待，不做可靠队列。
- **过往历史怎么补齐**：一台设备**第一次**同步时因为没有「已导出到哪」的水位，会整段全量推一遍，
  所以新装的设备能一次拿到对方全部历史。之后水位只会往前走；如果对端漏了某一包（旧版本覆盖写、
  包过期被删、本机换过库），用设置窗里的 **「重新推送全部历史…」** 清掉水位、下一轮重推全量。
  重推是幂等的，图片走 `synced_blobs` 台账，不会把原图重新上传一遍。
- 排查：面板底栏/设置窗会直接写错误原文 —— `PROPFIND: 401 Unauthorized` 是 WebDAV 口令不对，
  `x509: certificate signed by unknown authority` 是自签证书没勾，`…里没有同步口令` 是加密口令没写进去。

## 开发

```bash
go build ./...                   # 编译
go test ./...                    # 测试（全绿）
go vet ./...
GOOS=windows go build ./...      # Windows 交叉编译
go tool mygo build               # 打包 .app 与 dmg
python3 tools/thirdparty.py      # 依赖变了就重生成第三方许可证清单
sh tools/build-site.sh           # 渲染官网到 site/dist（版本号取自 mygo.json）
```

提交前装钩子（跑 vet + test + Windows 交叉编译）：`git config core.hooksPath .githooks`。

## 结构

```
main.go              入口：窗口 / 托盘 / 快捷键 / 单实例装配
internal/app         面板与设置窗的视图、动作、同步触发（按职责分文件）
internal/db          schema 与迁移（只追加）、查询、FTS5
internal/store       读写、去重、图片分片与回收
internal/clip        采集、写回、回环抑制、纯文本降级
internal/paste       粘贴注入（CGEvent / SendInput）
internal/sensitive   敏感应用过滤（前台应用身份）
internal/sync        WebDAV 增量同步 + 端到端加密
internal/backup      CNST1 加密容器
internal/update      检查更新（Gitee / GitHub / 自动 / 自定义源，只查不装）
tools/               发版、安装脚本、验证工具（非产品代码）
site/                官网静态页（中文默认 + en/，共用 style.css；纯静态不引 Node）
docs/                路线图、执行计划、发布流程
```

## 文档

| 文档 | 用途 |
| --- | --- |
| `docs/路线图.md` | 产品定位、技术决策、阶段状态、**12 条行为契约** |
| `docs/执行计划-下一步.md` | 当前状态与待做事项 |
| `docs/发布.md` | 打包、发版、双源分发、Homebrew / Scoop |
| `docs/变更记录.md` | 版本变更摘要（当前 1.3.5） |
| `docs/windows-能力对照.md` | Windows 侧说明：为什么两端等价、出问题先查哪、已知缺口 |
| `AGENTS.md` | 协作约定与框架坑位（开发前必读） |
| `docs/nsh-时代的历史坑.md` | nsh 0.5.1 与 Rust 时代的实测坑（历史参考） |

## 许可

MIT，见 `LICENSE`。二进制里链接的第三方代码各自保留原许可证，全文见 `THIRD-PARTY-LICENSES.md`。

## 相关

- 框架：[mygo](https://github.com/egoist/mygo)
- 上游参照实现：[EcoPaste](https://github.com/EcoPasteHub/EcoPaste)（行为契约的来源）
