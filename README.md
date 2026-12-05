# VidPeek · 网页视频本地影院

用 **GoX 语言（GX）** 写的桌面播放器：在浏览器里看到播放很卡的网页，把网页地址粘贴进来，
解析出页面里的 `<video>` / 视频直链，**在影院式播放器里本地流畅观看**。核心是播放；
多线程快取（HTTP Range 分块 + 断点续传）是让播放更稳的幕后手段。界面按 Apple Design Skill
（macOS utility / 2025+ HIG）设计。

![preview](preview.png)

## 它解决什么

网页里的视频常因为站点限速、广告脚本、编码适配而卡顿。VidPeek 把「找源 → 播放」搬到本地：
选中片源即可用远端源起播（不阻塞），同时 8/16 线程在后台快取到本地，完成后自动切成本地文件，
绕开网页解码开销。界面以影院舞台为唯一主角——26pt 片名、渐变氛围底、受光玻璃控制条。

## 架构

```
main.gx         GX 源码：Apple Design 影院界面 + signal 状态（左侧影院舞台 / 右侧片源栏）
bridge.go       手写 Go：Rust 后端装配、sniffer/下载引擎桥、离屏截图
sniffer/        纯 Go：抓取 HTML，提取 <video>/<source>/JS 内嵌的 mp4/m3u8 直链
e2e_test.go     端到端测试：本地服务 → 解析 → 8 线程下载 → 校验落盘
design.md       Apple Design 设计规格（token / 状态 / 文案 / 无障碍）
```

解析与下载都是纯 Go 能力，跑在桌面宿主的 `net/http` 上，**没有浏览器 CORS 限制**——这正是
做成桌面端而不是纯 Web 的动机。三端共用的 `runtime/download` 引擎提供多线程 Range 分块、
`.part.json` 断点续传与原子落盘。

## 构建与运行

依赖相邻仓库：`../gox-core`、`../gox-backend`（Rust 静态库需先 `bash gox-backend/rust/rust/build.sh`）。

```bash
bash build.sh          # gox build main.gx → main.go，再 go build → ./vidpeek
./vidpeek              # 运行桌面窗口
./vidpeek -offscreen -out .   # 无显示器下产出 preview.png + preview-tree.json
```

自定义下载目录：`GX_DOWNLOAD_DIR=/path ./vidpeek`（默认 `~/Videos/VidPeek`）。
编译需 Go 1.27.4（`GOTOOLCHAIN=auto GOSUMDB=sum.golang.org`）。

## 使用

1. 从浏览器复制网页地址，粘到右侧输入框，点「解析」；也可直接粘贴 `.mp4` / `.m3u8` 直链。
2. 在「可用视频」里点选一路——选中即开始后台快取，并在左侧影院舞台显示片名。
3. 点舞台底部控制条的播放键即可观看；远端源立即可播，不必等快取完成。
4. 快取完成后若未在播放会自动切成本地文件；线程数（4/8/16）在右侧栏底部调整，可取消快取。

## 支持范围与边界

- 解析：`http(s)` 页面里的 `<video src>`、`<source src>`、`<a href>` 及内嵌 JS/JSON 里的
  mp4/m4v/webm/mov/m3u8 直链；相对地址自动绝对化、HTML 实体解码、去重排序。
- 链接：`thunder://` / `magnet:` / `ed2k://` 可由 `runtime/download.ResolveURL` 还原，
  其中 magnet/ed2k 只解析出哈希、需外部 P2P 下载器（aria2），本工具不做 P2P 下载。
- m3u8/HLS：下载引擎会把清单当普通文件分块下载；**HLS 切片合并播放**尚未实现（见下）。
- 播放：本地 mp4/webm/mov 走 Rust 后端 ffmpeg 解码；需系统安装 ffmpeg（按 `FFMPEG_PATH`/`PATH` 探测）。

## 后续可选增强

1. HLS 清单解析 + 分片合并（ffmpeg `-i local.m3u8` 或直接合并 ts）。
2. 站点登录态：把浏览器 Cookie 通过 `Options.Header` 注入下载请求。
3. 自动嗅探：粘贴 URL 后并行探测 og:video / JSON-LD 里的媒体地址。
4. Web 端复用：用 `download.Sink` + StreamSaver 做浏览器落盘版本（CORS 取决于站点）。
