# 视频快取 VidPeek — Apple Design 设计规格

> 依据 `apple-design-skill`（2026-11-19 HIG 快照，Liquid Glass 时代）+ `gox-core/docs/APPLE_DESIGN.md`。
> 本文件是 skill 的 Step 0（Frame）+ 设计 workflow 的 token 计划与状态设计，界面实现见 `main.gx`。

## Step 0 — Frame

- **Platform / stack**：macOS 桌面（gox GX → Rust/winit 后端），单一工具窗口。
- **Surface**：utility（安静的 chrome，近乎不可见的动效，不做旗舰式滚动叙事）。
- **The job**：把网页地址变成可本地流畅播放的视频——粘贴 URL、提取 `<video>` 源、多线程下载、本地播放。
- **Artifact**：可运行的 GX 代码 + 离屏截图（`preview.png`）。截图能验证配色/布局/圆角/状态，不能验证 VoiceOver 顺序与真实下载吞吐。
- **Mode**：Build（按已定设计实现）+ Review（对截图自检）。

## 结构（macOS split view  idiom，单窗口无顶层 tab）

```
┌──────────────────────────────────────────────────────────────┐
│  ▣  视频快取            LOCAL PLAYBACK           960×640     │  toolbar（不透明，非玻璃）
├──────────────────────────┬───────────────────────────────────┤
│ 1 网页地址               │ 3 高速下载                        │
│ [ URL input        ][解析]│ 选中源 · 线程 4/8/16              │
│ 状态：解析中 / N 个视频   │ ███████░░░ 62%  12.4 MB/s        │
│                          │ [开始下载][取消]                   │
│ 2 视频源                 ├───────────────────────────────────┤
│ ● MP4  sample.mp4        │ 4 本地播放                        │
│   https://cdn/.../a.mp4  │ [ video 区域 / 空态 ]             │
│ ● M3U8 live/index.m3u8   │ [播放][暂停][重新播放]             │
│   https://cdn/.../b.m3u8 │                                   │
└──────────────────────────┴───────────────────────────────────┘
```
左列是「输入与对象」（source list），右列是「动作与结果」（detail）。左侧宽度 420pt，右侧弹性。

## Tokens（明暗双主题；默认深色。）

系统色用 2025+ HIG 快照值，**不用** stale 的 `#007AFF`/`#FF3B30`。

| 角色 | 浅色 | 深色 | 用途 |
|---|---|---|---|
| windowBg | `#ffffff` | `#1e1e1e` | 窗口底（不透明） |
| groupedBg | `#f2f2f7` | `#000000` | 分组底 |
| surface / card | `#ffffff` | `#2c2c2e` | 卡片（**不透明受光面**，非模糊玻璃） |
| input | `#ffffff` | `#1c1c1e` | 输入底 |
| separator | `#c6c6c8` | `#38383a` | hairline 描边 |
| label | `#1d1d1f` | `#f5f5f7` | 主文字 |
| label2 | `#6e6e73` | `#a1a1a6` | 次文字（≥4.5:1） |
| accent | `#0088FF` | `#0091FF` | 唯一交互 tint |
| accent-ic | `#1E6EF4` | `#5CB8FF` | ≤17pt 彩色小字 |
| success | `#34C759` | `#30D158` | 完成态 |
| danger | `#FF383C` | `#FF4245` | 错误/取消（非主按钮） |

- **排版**：title2 17/bold（窗口标题）、headline 13/bold（卡片标题）、body 13（正文）、footnote 10（URL 与辅助）。中文省略 letter-spacing。
- **间距**：8pt 网格（4/8/12/16/20/24）。窗口 padding 20，卡片内 14/16，列间距 16。
- **形状**：卡片/面板 `corner-style="continuous"`（squircle，半径 12/14）；徽章与线程选择器用 pill（999）；嵌套元素半径 = 父半径 − inset（ConcentricRadius 口径）。**内容层不用玻璃/模糊**——本工具没有功能性浮层，因此不使用 Liquid Glass。
- **动效**：仅下载进度条宽度过渡（quick 0.15s）；无自动播放动画；Reduce Motion 下退化为即时更新。
- **Signature**：「URL → 视频源 → 本地播放」三段编号流，是 quiet utility 的克制 signature；不做装饰性元素。

## 状态（每个都设计）

| 状态 | 触发 | 界面表现 |
|---|---|---|
| 首次运行 | 无 URL | 输入框占位提示，源列表空态「粘贴地址后点解析」，播放器空态 |
| 解析中 | 点解析 | 状态行 accent 色「正在解析…」，禁用重复解析 |
| 解析成功 | 有结果 | 状态行 success 色「找到 N 个视频源」，列表可点选 |
| 直链 | 输入即 mp4/m3u8 | 单条候选，跳过抓取 |
| 解析失败 | 网络/404 | 状态行 danger 色「解析失败：原因」，保留原 URL 供修改 |
| 下载中 | 开始下载 | 进度条 + 百分比 + 速度 + 已下载，取消按钮可用 |
| 下载完成 | done | 进度 100%，播放器装载本地文件并自动播放 |
| 下载出错 | error | danger 状态行，允许重试 |
| 空列表 | 页面无视频 | 「未发现可下载的视频，试试直接粘贴 .mp4 链接」 |

## 文案（按钮以动词开头，title-style）

解析视频 / 开始下载 / 取消下载 / 播放 / 暂停 / 重新播放 / 4/8/16 线程。
错误文案给下一步动作，不只报错。

## 无障碍

- 按钮/输入框走预制 widgets，默认 28pt 高（macOS 默认），点击热区达标。
- 状态不只靠颜色：同时有文字（「解析失败：…」）。
- 键盘可达：输入框聚焦由 Rust 后端 IME 接线处理。
- Reduce Motion：进度条即时更新（无过渡）。

## 验证

- `python3 /tmp/apple-design-skill/apple-design/scripts/audit.py main.gx design.md`（静态 lint，若该脚本不支持 .gx 则以人工对照 gate 为准）。
- 离屏截图 `preview.png`：明暗/宽窄下人工检查圆角、层次、对比度。
