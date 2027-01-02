<p align="center">
  <a href="https://xiao1icheng.github.io/persona-lark/"><strong>官网 ↗</strong></a> ·
  <a href="https://github.com/xiao1icheng/persona-lark/releases/latest" title="下载最新正式版"><strong>下载 ↓</strong></a> ·
  <a href="https://xiao1icheng.github.io/persona-lark/#scenarios">演示</a> ·
  <a href="#快速开始">快速开始</a>
</p>

https://github.com/user-attachments/assets/fb1537e8-ce7c-44f6-a069-36b4641cf181

<p align="center">
  <sub>点 ▶ 播放，默认静音</sub> ·
  <a href="https://www.bilibili.com/video/BV13y2Gz9Esn/"><strong>去 B 站观看 ↗</strong></a>
</p>

**Persona Lark** 让你在飞书 / Lark 里指挥本机的 AI 编程工具。群里有人报 Bug，把原话交给 AI 排查。离开工位后，也能在手机上确认修复计划、看进度、改要求。

用 **Codex 或 Claude Code** 就能独立运行。接入 **Persona Hub** 后，可以让开发、测试和审核分头工作。飞书机器人使用长连接，无需公网服务器。

## 演示前半小时，群里炸了

> “列表里有 128 条，怎么只导出了 20 条？”

| 时间 | 你和 AI 团队怎么处理 |
| --- | --- |
| **09:30** | **发现问题。** 组长是你设置的重点关注人。即使他没 @ 你，消息雷达也能从已授权的群聊里找到这条反馈。 |
| **09:34** | **分头排查。** 把原话和摘要交给 Persona 总管。测试复现问题，开发发现导出只取了第一页。 |
| **09:42** | **手机拍板。** 审核角色检查方案后，你在飞书收到计划卡，确认范围后点一下就能开工。 |
| **09:52** | **临时改要求。** 在导出任务下回复 `/steer 这次只导出华东的数据`。导出任务按新要求继续，另一边的文档任务照常跑。 |
| **09:59** | **核对结果。** 全量 128 条，筛选后 41 条。你在原会话核对两组复测结果，再回复项目群。 |

[在官网试一遍这五步 →](https://xiao1icheng.github.io/persona-lark/#scenarios)　演示使用示例数据，不连接你的飞书或代码仓库。

## 核心特性

- **只改一件事，其他任务照常跑。** 回复任务消息，或用 `/steer 任务ID 新要求` 指定任务。还在排队就合并新要求并提至 P0，正在执行的 Persona 任务会中断当前回合，沿用原会话和工作目录继续。
- **谁来做、同时做几件，由你决定。** 给不同角色指定模型，按需加测试、运维或文档角色。并发数可在 1–16 之间调整。暂停派发时，已经开工的任务继续执行。
- **电脑等你确认，手机接着办。** 在飞书确认 Persona 的执行计划，也能在一张卡片里回答多个问题。需要桌面操作时，按卡片提示回到原客户端，处理后卡片同步更新。
- **主账号没额度，备用账号接手。** 配置多个账号后，遇到限流或额度耗尽可切换备用账号。Persona 角色的首选账号恢复后，按原优先级回切。[多账号配置](docs/MULTI_ACCOUNT_FAILOVER.md)
- **回复前有草稿，查资料有出处。** 私聊和群里 @ 你的消息可以先拟稿再确认。同步飞书 Wiki、云文档或本地 Markdown 后，各角色按授权检索，云端结果附原文链接。
- **改代码前，查查谁在动同一条分支。** 启用团队协同黑板后，发 `/conflicts 仓库名 分支名` 查询同事登记的在改分支。用 `/team` 查看近期改动、踩坑记录和发版通告。

### [v2.8.0](https://github.com/xiao1icheng/persona-lark/releases/tag/v2.8.0) 的三处变化

- **研发编码与业务排查双轨隔离。** 单指挥机器人支持独立并发池与规则 + 轻量模型两级自动分流，长耗时编码不再阻塞线上业务反馈；支持 `/ops`、`/code`、`/queue dev|ops` 指令，卡片可一键切轨并携带已查出的排查摘要。
- **隔离的群机器人受限指令路由。** 可按白名单群聊配置独立机器人命令钩子，群内 `@` 机器人只触发确定性本地脚本并回传结果卡片，与主 AI 会话完全物理隔离。
- **高负载容错与审批终态更稳。** 精准区分 Persona 在线繁忙与真正离线，避免高负载误降级；合并转发内容不再被误判为写操作，群聊 409 只读跟踪与 202 排队恢复保护完整收口。

## 快速开始

### 1. 选择运行方式

| 你已经有 | 怎么接入 |
| --- | --- |
| 一个本地 AI 工具 | 选独立模式 `standalone`。在本机安装并登录 `codex`、`claude`、`agy` 或 `codebuddy` 其中一个。 |
| Persona Hub | 选 `persona` 使用多角色协作和侧边栏。Hub 运行在 macOS、Linux 或 Windows 的 WSL2 中。 |
| Hub 和本地 AI 工具 | 选 `auto_fallback` 优先使用 Hub，在 Hub 不可用时尝试由本机工具接手。 |

### 2. 安装 Persona Lark

先准备 Node.js 20+ 和 `@larksuite/lark-cli`。在[官网下载区](https://xiao1icheng.github.io/persona-lark/#download)选择系统，下载安装包，复制对应的 SHA-256 校验命令核对文件。也可以直接打开 [GitHub Releases](https://github.com/xiao1icheng/persona-lark/releases/latest)。

- **macOS 13+**　按 Apple Silicon 或 Intel 选择 `.dmg`，打开并拖入“应用程序”。
- **Windows**　x64 可直接运行 `.exe`。使用 x64 或 ARM64 的 `.zip` 时，解压后双击 `Install-Wizard.bat`。
- **Linux**　按 x86_64 或 ARM64 选择 `.tar.gz`，解压后在包目录中运行 `./install.sh`。

### 3. 让机器人回第一张卡

1. 在飞书或 Lark 开放平台创建企业自建应用，启用机器人和长连接。配置 [消息收发所需权限](internal/lark/client.go#L599-L622)，订阅消息事件 `im.message.receive_v1` 和卡片回调 `card.action.trigger`。
2. 按安装向导绑定指挥机器人，填入 App ID、App Secret 和**你在该应用下的 Open ID**。日报机器人可留空，后续可用它单独接收早晚报、周报和告警。
3. 启动桥接服务，私聊指挥机器人发送 `/help`。收到快捷指令卡后，发 `/cwd` 查看当前工作目录，或发 `/queue` 查看任务看板。

> [!IMPORTANT]
> 向导把 Open ID 标为选填，但指挥机器人会核对发送人。白名单为空时，机器人会拒绝指令。收不到帮助卡，先检查本人 Open ID、应用权限和长连接状态。

macOS 和 Linux 安装包已内置 [飞书协同扩展](extensions/lark-studio/)。接入 Persona 后，在「飞书协同 → 飞书桥接与知识库」绑定机器人，在「多模型与工作角色」配置团队。

## 常用指令

在飞书里私聊指挥机器人，每次发一条。把示例里的任务 ID 换成进度卡上的实际 ID。

| 发给机器人 | 用途 |
| --- | --- |
| `/progress` | 看哪些任务还在跑、进行到哪一步。 |
| `/steer tsk_ab12 改为只导出华东` | 只调整这一个任务。 |
| `/queue add 补充导出边界测试` | 先放进暂存区，手动入队后才会执行。 |
| `/ops <内容>`、`/code <内容>` | 强制走业务排查快车道或研发编码轨道（开启双轨后生效）。 |
| `/queue size 4`、`/queue dev 2`、`/queue ops 3` | 热调总并发或研发/业务双轨独立槽位（1–16），缩小时让在途任务自然结束。 |
| `/queue pause`、`/queue resume` | 暂停或恢复自动派发。 |
| `/kb team 发版规范` | 在授权的团队知识库里查找发版规范。 |
| `/review 检查导出逻辑的分页边界` | 让审核角色只读检查代码。 |

独立模式下，请为 `/review`、`/fast` 等只读任务配置支持只读执行的工具，例如 Codex 或 Claude Code。当前的 CodeBuddy 适配器会拒绝只读任务。

## 进阶使用

<details>
<summary><strong>从源码运行和配置工作角色</strong></summary>

在仓库根目录用 Go 1.27.4 或更高版本编译。以下示例使用 macOS / Linux 终端。

```sh
go build -o dist/persona-lark ./cmd/persona-lark
./dist/persona-lark version
./dist/persona-lark help
```

首次配置运行 `./dist/persona-lark init --exec-mode standalone`。跟随向导检查环境、选择模型、绑定机器人和配置后台服务。使用 Persona Hub 时把 `standalone` 换成 `persona` 或 `auto_fallback`。

如果暂时不接飞书，也可以先用已登录的 Codex 只读检查仓库。

```sh
./dist/persona-lark standalone-run --provider codex --prompt "查找测试入口" --cwd . --readonly=true
```

下表每行是独立的用法，在子命令前加 `./dist/persona-lark`。

| 子命令 | 用途 |
| --- | --- |
| `setup-model --status` | 检查模型和角色配置。 |
| `setup-model --primary-provider claude --scale-role dev --add-template qa` | 选择 Claude，增加一名开发和一名测试。每执行一次都会新增角色。 |
| `setup-sidebar` | 探测本机 Hub 地址，安装或修复侧边栏扩展。 |
| `persona-login --target lark --open` | 从 Lark 左侧栏打开 Persona。换成 `browser` 可在浏览器打开。`persona-login --target copy` 生成个人登录链接，请勿分享。 |
| `doctor` | 运行环境和连接检查。 |
| `service status` | 查看后台服务状态。需要手动运行时，在不同终端分别启动 `studio` 和 `bridge`。 |
| `quota-reconcile --status` | 查看 Persona 配额状态。用 `quota-reconcile --run` 立即巡检并调整绑定。 |
| `kb-sync` | 同步已配置的知识源。 |
| `kb-query --query "发版规范" --scope all --role main` | 以指定角色检索团队和本地资料。 |
| `journal --verify` | 校验消息投递日志的 SHA-256 哈希链。 |

</details>

<details>
<summary><strong>个人私聊智能卡片与本地风格自学习</strong></summary>

指挥机器人和个人消息监控分开配置。若要启用拟稿和消息雷达，先用个人身份登录 Lark CLI，按需授权消息搜索、读取和回复。把下面的 `<profile>` 替换成已登录的个人配置名。雷达还需在「消息与老板雷达」中开启并设置重点关注人。已有 Studio 服务时，请把环境变量交给现有服务，避免重复启动。

```sh
STUDIO_INBOX_PROFILE='<profile>' \
STUDIO_INBOX_DRAFTER=auto \
STUDIO_INBOX_DEBOUNCE_SEC=12 \
./dist/persona-lark studio
```

- `auto` 按 Codex、Gemini、Claude、GLM、本地 Qwen 的顺序尝试可用的拟稿工具。同一私聊的连续消息会合并拟稿。默认等你确认，也可以在「消息与老板雷达」修改或忽略草稿。
- 可选开启低风险私聊智能直回。必审联系人和触发风险规则的消息仍需确认。群里 @ 你的简短确认消息可单独设置为点表情、短回复或人工处理。
- 本机数据目录的 `style_memory.json` 保存筛选后的回复风格样本。接入外部模型前，请核对团队允许发送给模型的数据范围。
- 需要从内部系统查询事实时，可参考[只读取证脚本](templates/evidence-hook.example.sh)。

</details>

<details>
<summary><strong>打包发行与扩展接口</strong></summary>

从仓库根目录运行 `go run ./cmd/persona-lark leak-check --dir .` 检查敏感信息。按目标平台选择对应的 [macOS](packaging/build-macos.sh)、[Linux](packaging/build-linux.sh) 或 [Windows](packaging/build-windows.sh) 打包脚本。

推送形如 `v2.8.0` 的新版本标签会触发[发行工作流](.github/workflows/release.yml)。泄露检查、脚本检查和 Go 竞态测试通过后，Ubuntu 构建 macOS 双架构 DMG 和 Linux 压缩包，Windows 构建安装程序和便携包。工作流核对全部 9 个文件与各平台的 SHA-256，再将它们和校验清单一起发布到 GitHub Releases。

手动运行此工作流可演练打包和校验。下载 `release-bundle` 即可验收，演练不会创建或覆盖 Release。

正式发版成功后，[Pages 工作流](.github/workflows/pages.yml) 会从 GitHub 最新正式版读取附件，核对 `SHA256SUMS.txt`，自动更新官网的版本、下载链接和校验值。校验失败时保留线上页面。修复后可在 `main` 手动重跑 Pages，无需重新发版。已登录 GitHub CLI 的开发者可用 `python3 packaging/build_site.py` 在 `dist/site/` 生成同一份静态页面。

项目将[聊天渠道](internal/channel/)、[任务执行器](internal/executor/)与[状态存储](internal/store/)分开实现。目前接入的聊天平台为飞书和 Lark。更多细节见[工程架构](docs/ARCHITECTURE.md)。

</details>

---

[官网](https://xiao1icheng.github.io/persona-lark/) · [下载与校验](https://xiao1icheng.github.io/persona-lark/#download) · [版本记录](https://github.com/xiao1icheng/persona-lark/releases) · [早期演进](https://github.com/xiao1icheng/persona-lark/blob/v2.6.1/README.md#版本演进) · [问题反馈](https://github.com/xiao1icheng/persona-lark/issues) · [MIT 许可证](LICENSE)
