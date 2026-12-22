# VidPeek · 网页视频本地影院

用 **GoX 语言（GX）** 写的桌面播放器：在浏览器里看到播放很卡的网页，把网页地址粘贴进来，
解析出页面里的 `<video>` / 视频直链，**在影院式播放器里本地流畅观看**。核心是播放；
多线程快取（HTTP Range 分块 + 断点续传）与**本地多段缓冲代理**是让播放更稳的幕后手段。
界面按 Apple Design Skill（macOS utility / 2025+ HIG）设计。

![preview](preview.png)

## 它解决什么

网页里的视频常因为站点限速、广告脚本、编码适配而卡顿。VidPeek 把「找源 → 播放」搬到本地：
选中片源点播放后，直链会走一个**本地多段缓冲代理**——`RangeBuffer` 用 N 个线程并行 HTTP Range
预取远端数据的多个分段，维护一个从播放位置向前看的预取窗口，本地代理再把这些字节喂给 ffmpeg。
播放器读的是本地 `127.0.0.1` 地址，因此能边下边播、多线程预取、拖动进度条即时 seek，绕开网页
解码开销与单连接限速。同时后台 8/16 线程把整文件快取到本地，完成后自动切成本地文件（此后不再
占用缓冲）。界面以影院舞台为唯一主角——26pt 片名、渐变氛围底、受光玻璃控制条。

## 架构

标准 Go 项目布局：go.mod 在根目录，主程序源码在 `cmd/vidpeek/`，可分发产物统一在 `dist/`。
源码树保持纯净——只放 `.gx` 真源和手写 `.go`，不残留任何转译产物；转译由 `gox dist` 整体
镜像到同级目录 `gxdist/`，构建与测试都在镜像里进行。

```
cmd/vidpeek/     主程序源码（package main，GX 真源 + 手写 Go 同包，无转译产物）
  ├─ *.gx        GX 真源（拆分为 5 个同包文件）：
  │              state（sig/const 令牌）/ actions（业务动作）/ widgets（小组件）
  │              / stage（播放舞台）/ app（装配 + main 入口）
  ├─ bridge.go   手写 Go：Rust 后端装配、sniffer/下载引擎桥、多段缓冲代理、剧集切换、离屏截图
  ├─ streambuffer.go  多段缓冲核心：N 线程 HTTP Range 并行预取 + 预取窗口 + seek + 无 Range 降级
  ├─ streamproxy.go   本地边下边播代理：127.0.0.1 随机端口，完整 Range/206/416/HEAD 语义喂给 ffmpeg
  ├─ hlsfetch.go      HLS 并发下载分片 + AES-128 解密 + ffmpeg 合并为 mp4
  └─ *_test.go        端到端/单元：解析→下载→校验、HLS 合并、剧集切换、多段预取、代理语义
sniffer/         纯 Go：HTML 视频直链提取 + 剧集列表解析（episode.go）+ HLS 解析（hls.go）
                  + 浏览器兜底：Windows 用系统 WebView2，其它平台用 rod 无头 Chrome
gxdist/          gox dist 生成的完整可编译镜像（转译产物 + 手写 Go + sniffer + go.mod，
                  replace 路径自动重写；构建/测试在此进行，不提交）
docs/            设计规格（design.md）、演示视频（demos/）、界面截图
verify/          真机/沙箱验证脚本与报告（滚动、文字居中、虚拟滚动等专项）
dist/            构建产物：vidpeek(.exe) + ffmpeg(.exe) + ffprobe + wglcompat.dll（可分发）
```

解析与下载都是纯 Go 能力，跑在桌面宿主的 `net/http` 上，**没有浏览器 CORS 限制**——这正是
做成桌面端而不是纯 Web 的动机。三端共用的 `runtime/download` 引擎提供多线程 Range 分块、
`.part.json` 断点续传与原子落盘。

## 构建与运行

依赖相邻仓库：`../gox-core`、`../gox-backend`（Rust 静态库需先 `bash gox-backend/rust/rust/build.sh`）。
可选外部依赖：Windows 需系统自带 Edge WebView2 Runtime（Win10/11 基本预装，**不随应用打包浏览器**）；
Linux/macOS 的浏览器兜底需系统有 Chrome/Chromium（可用 `BROWSER_BIN` 指定，未安装则自动降级）；ffmpeg（播放与 HLS 合并用）。

```bash
bash build.sh          # gox dist 把整个项目镜像到 gxdist/，在镜像里 go build → dist/vidpeek
bash test.sh           # gox dist 镜像 + 补测试资源，在镜像里 go test ./...
dist/vidpeek           # 运行桌面窗口
dist/vidpeek -offscreen -out .   # 无显示器下产出 preview.png + preview-tree.json
```

`gox dist` 把整个项目（转译产物 + 手写 Go + sniffer 子包 + go.mod/go.sum）整体镜像到
`gxdist/`，源码树只留真源。它会自动把 go.mod 的相对 replace 目标改写为相对 `gxdist/`
的路径，所以镜像可独立 `go build`。图标资源 `app.syso` 由 build.sh 手动补进镜像
（`gox dist` 只镜像 `.go`）。测试同理在镜像里跑——`test.sh` 会把 `_test.go`、`.gx` 真源
与 `ai_upscale.py` 补进镜像后再 `go test`。

`dist/` 是唯一可分发产物目录：build.sh 把可执行文件与裁剪版 ffmpeg/ffprobe 都输出到此处，
打包时 CI 再补入 `wglcompat.dll`。`dist/` 整个目录可直接压缩分发。

**零配置 ffmpeg（推荐）**：程序按 `FFMPEG_PATH → 应用同目录 → PATH` 定位 ffmpeg。
随包携带一个裁剪版即免安装（约 3.8MB，对比完整版 80MB+）：

```bash
bash scripts/build_ffmpeg.sh linux     # 或 windows（需 mingw-w64）
bash build.sh                          # 自动把 bundled/ffmpeg/<平台>/ffmpeg 复制到 dist/（exe 同目录）
```

裁剪版只保留播放所需能力（H.264/HEVC/VP9/AAC 解码、mp4/ts/flv/hls 解封装、
rawvideo 输出、http/https 网络协议）。`scripts/build_ffmpeg.sh` 首次会下载 FFmpeg 源码，
可用 `FFMPEG_SRC` / `FFMPEG_VERSION` 覆盖。未随包时自动回退系统 PATH 里的 ffmpeg。

自定义下载目录：`GX_DOWNLOAD_DIR=/path dist/vidpeek`（默认 `~/Videos/VidPeek`）。
编译需 Go 1.27.4（`GOTOOLCHAIN=auto GOSUMDB=sum.golang.org`）。

### 冷启动

`build.sh` 用 `go build -ldflags="-s -w"` 去除 DWARF 调试段与符号表——Rust 静态库
（LTO fat）会把 `.debug_*` 带进最终 ELF，导致二进制 35MB→26MB。冷启动时首次从磁盘
加载代码页的开销随之下降（清 page cache 的极端条件下实测约 2.9s→2.6s，热启动仍 ~290ms）。
诊断方法：`GX_BOOT_PROFILE=1 dist/vidpeek` 打印启动各阶段耗时（Go 侧 `[boot-go]`、Rust 侧
`[boot]`，默认零开销）。

实测结论：冷启动大头是**首次从磁盘加载可执行文件代码页**，而非 shader 编译——
冷态 shader 管线编译仅约 25ms、Rust 初始化约 418ms（热态 32ms）。不用 UPX 压缩：
虽能把 26MB→9.5MB、冷启动再降约 10%，但运行时解压让热启动从 ~290ms 恶化到 ~880ms
（3×），日常重复打开更吃亏。

## 使用

1. 从浏览器复制网页地址，粘到右侧输入框，点「解析」；也可直接粘贴 `.mp4` / `.m3u8` 直链。
2. 在「可用视频」里点选一路 —— 选中即开始后台快取，并在左侧影院舞台显示片名。
3. 点舞台底部控制条的播放键即可观看：直链走本地多段缓冲代理，边下边播、多线程预取，
   拖动进度条即时 seek；m3u8 则先由 HLS 链路合并再播。
4. 快取完成后若未在播放会自动切成本地文件并释放缓冲代理；线程数（4/8/16）同时决定预取并发数，
   在右侧栏底部调整，可取消快取。

**片名与集数**：影院舞台顶部信息条显示**电视剧 / 视频名称**（抓页面 `<title>` 提取并清洗，如
「牧神记」，主标题）与**第几集 / 共几集 · 格式**（如「第 3 / 10 集 · MP4」，副标题）；
无剧名时回退到集标题或片源标签。信息只在顶部展示，不叠加到视频画面上。

**画面比例与全屏**：视频舞台固定为主流的 **16:9**，画面按原始比例居中铺满、不会被拉伸变形
（渲染层用 `contain`）；窗口缩放或全屏时，bridge 会读取真实窗口尺寸重新算出 16:9 的像素尺寸回投，
画面始终铺满且比例正确。点控制条右下角的全屏按钮，或按 **F11** 即可进入/退出全屏（注：ESC 被
后端保留为退出应用，不用于退出全屏）。

**剧集（上一集/下一集）**：解析视频站页面时，会自动提取「第N集 / EP N / 第N话」链接组成剧集列表。
点右侧「剧集」网格的集数，或舞台控制条的「上一集 / 下一集」即可切换。若某集链接是剧集页而非
视频直链，会自动抓取该页提取视频源（优先 m3u8）并启动快取。

**快放 / 慢放（倍速）**：舞台控制条的倍速控件为「− 倍速 +」三按钮：点 **+** 加速、点 **−** 减速，
档位为 **0.25× / 0.5× / 0.75× / 1× / 1.25× / 1.5× / 2× / 3× / 4×**，点中间的数字一键回到 **1×**。
变速时画面按墙钟节流呈现、声音由 ffmpeg `atempo` 滤镜同步变速，音画保持对齐；切换倍速会从当前
进度继续播放，不回退到开头。

## 支持范围与边界

- 解析：`http(s)` 页面里的 `<video src>`、`<source src>`、`<a href>` 及内嵌 JS/JSON 里的
  mp4/m4v/webm/mov/m3u8/mpd 直链；相对地址自动绝对化、HTML 实体解码、去重排序。
- 链接：`thunder://` / `magnet:` / `ed2k://` 可由 `runtime/download.ResolveURL` 还原，
  其中 magnet/ed2k 只解析出哈希、需外部 P2P 下载器（aria2），本工具不做 P2P 下载。
- m3u8/HLS：完整支持。解析 master 选最高码率变体 → 并发下载所有分片与 AES-128 密钥 →
  改写本地 playlist → ffmpeg 合并封装为 mp4（`hlsfetch.go`）。已通过明文与加密 HLS 的端到端测试。
- 剧集：`sniffer.Episode` 从 `<a>` 锚文本与 JS/JSON 对象里提取带集数的链接，中文数字
  （「第十二集」）、`EP05`/`第8话` 均支持，按集数排序去重。
- 苹果 CMS 加密站：页面没有直链时（如 `player_aaaa` + `playData` + AES 的 v2player/233dm
  一类），`sniffer/maccms.go` 会走「资源 ID → 第三方播放器 → AES-CBC 解密」链路兜底解析出
  真实 CDN 直链；普通站点零开销，非此类站点安全跳过。密钥在 `maccmsKey` 集中配置，站点
  换播放器时改一处即可。
- **浏览器兜底（站点无关）**：以上都拿不到时，内嵌浏览器真正加载页面、等 JS 把播放地址
  写进 `<video>` 后再读 `src`/`currentSrc`；跨域播放器 iframe 会被当作顶层页面再加载一次。
  这样不管站点用什么加密/混淆，只要网页能播就能解析。默认仅在前两级失败时自动启用。
  - **Windows**：`sniffer/browser_windows.go` 用系统自带的 **Edge WebView2 Runtime**，
    在独立 goroutine 里起隐藏窗口渲染，拿到 URL 即退出。浏览器本体复用系统组件，应用
    只内嵌一个几百 KB 的加载器，**不打包 Chromium、不增大安装包体积**。
  - **Linux/macOS**：`sniffer/browser_other.go` 用 **rod**（CDP）驱动系统已安装的
    Chrome/Chromium（或 `BROWSER_BIN`），同样不打包浏览器；未安装则安全降级为纯 HTTP 解析。
  - 可用 `GX_SNIFF_BROWSER=1` 强制开启兜底。
- 播放：本地 mp4/webm/mov 走 Rust 后端 ffmpeg 解码；需系统安装 ffmpeg（按 `FFMPEG_PATH`/`PATH` 探测）。

## 增强能力与后续计划

已完成的增强：

0. **流畅滚动**：渲染后端对滚动帧做两级缓存复用——滚动只平移图元、不重建整棵子树：
   - **emit 段复用**（v0.2.9）：滚动容器子树整段命中，只按位移平移图元。
   - **签名表跨帧复用**（v0.2.10）：纯滚动帧跳过全树签名重算（每帧对 131 集 262 节点
     重算签名是卡顿主因，占单帧 69%）。用排除 scroll 位移的内容签名判定"内容未变"
     即复用上一帧签名表，滚动容器强制 miss 走全量 emit，子树照常段平移。
   - 实测：真实嵌套剧集区（容器→flex-wrap→131×(div>span)）滚动 `from_scene`
     从 **3.38ms 降到 1.09ms/帧（3.1×）**，131 集连续滚动不再一卡一卡。
   - 橡皮筋回弹保留且及时（v0.2.11）：滚到顶/底会拉伸后自动弹回贴边，不留大片空白。
     越界方向给惯性单独阻尼（短 tau 快速耗尽冲量、尽早触发回弹），贴底耗时从约 3.4s 降到约 1s，
     界内滚动手感不变（回弹弹簧观感不变）。
   - 连续滚动不卡死（v0.2.12）：到底后继续滚、再反向滚曾出现"滚很久才动一下"——根因是
     越界位移无上限累积（内部 pos 冲到视口高的数倍，显示值早已饱和却拖慢回弹、反向要先抵消
     一大段不可见位移）。修复：越界 pos 夹紧到 ±1×视口高，连续滚轮每次都跟手、反向立即响应。
   - 反向滚内容不空白（v0.2.13）：滚到底后反向滚曾出现"滚一下滚动条就不见、剧集网格整屏空白"。
     根因是 emit 缓存与视口剔除的交互：文本 emit 会剔除视口外的集，导致不同 scroll 位置缓存的
     文本子集不同；剧集 chip 签名不含 scroll，跨位置命中旧段只做坐标平移、段内还是旧位置的集，
     于是反向滚画出一屏视口外的集（看着像空白）。修复：滚动容器子树 emit 不再做视口剔除，
     图元完整入缓存段、靠 GPU 绘制端 clip 裁剪（视觉不变、性能不退化）；同时反向冲量直接替换
     被旧惯性压制的速度、越界区反向滚一次性收回不可见位移，反向第一下就跟手。
   - 构建：build.sh 的 `go build` 加 `-a` 强制全量重链——Go 缓存只按 #cgo LDFLAGS 字符串判断
     依赖、不感知静态库内容变化，旧实现会把已修复的后端滚动逻辑漏在 release 之外。
   - 滚一下就被弹回/滚动条消失（v0.2.14）：小步滚动后再次滚像滚不动、滚动条随即淡出（并未滚到底）。
     根因是 scroll-top 属渲染端镜像树的「表现层状态」——Go 树从不声明它，由滚动物理逐帧打补丁。
     视频播放/进度更新会间歇触发 Go 重发全量帧（GRX1/FullSync），后端 `from_frame` 重建整棵树时
     丢掉该补丁 → 剧集容器 scroll-top 瞬间归 0、滚动位置弹回顶部、thumb 不动导致滚动条淡出。
     修复：全量帧重建前按 nid 递归收集所有非零 scroll-top，重建后按 nid 恢复（nid 跨帧稳定，
     换片源容器重建则自然不恢复）。增量帧路径不受影响。
   - 没播放时滚一下就不动/滚动条消失（v0.2.15）：**不播放视频、只滚剧集列表**时，滚一下能动、
     再滚就滚不动，滚动条随即消失。根因是惯性帧没置脏——`tick_scroll` 逐帧推进惯性、写回
     scroll-top 后没置 `frame_dirty`，而滚动偏移是烘焙进 DisplayList 的；滚轮当下那一帧由
     滚动路由置脏重建一次，之后的惯性帧 `need_rebuild=false` 沿用旧帧、画面冻结，滚动条
     thumb 位置也不更新、idle 累积到 1.7s 后淡出。播放时 Go 每帧发帧恰好掩盖此问题，不播放
     才暴露。修复：惯性推进产生可见变化时置 `frame_dirty`，走 emit 纯滚动帧缓存路径（不牺牲
     性能）。后端 rust-v0.5.6。
   - 滚动不丝滑/被弹回/卡住（v0.2.16）：真机抓 `GX_SCROLL_DEBUG` 逐帧序列定位（不再靠推测）——
     每次滚轮 `pos+=delta` 瞬间跳 40px（连滚一卡一卡）；`vel` 线性累加 480→959→498→972 失控，
     pos 撞越界夹紧上限 432 饱和、display 卡死 264.26 完全不动（滚一下就不动/滚动条消失/被弹回）；
     一次物理滚动还连发两个 wheel 事件（间隔 0.3ms）让速度瞬间翻倍。修复：位移完全由速度积分
     推进（去掉 pos 跳变，gain 12→15 保持单次距离）；同向软累加 `vel=vel*0.7+impulse` 稳态有界；
     8ms 去重窗口合并同一次手势连发（不误伤 ≥16ms 手动连滚）；保留越界反向收回。真机实测静止
     帧 13→1、速度不翻倍、pos 不饱和、回弹平滑。后端 rust-v0.5.7。
1. **站点登录态**：全局请求头注册表贯通 sniffer 抓取、多线程下载、多段缓冲播放与 HLS/DASH 分片下载。
   - **自动同步 Chrome Cookie**（推荐）：粘贴网页地址点「解析」时，自动从本机 Chrome/Edge/Chromium
     读取该站点 Cookie 并注入（只读本地 SQLite，不联网不上传）。也可点片源栏的「同步 Cookie」按钮手动刷新。
     支持多 profile（Default / Profile N）合并去重，Windows 用 DPAPI、macOS 用 Keychain、Linux 用固定口令派生密钥。
     可用 `GX_CHROME_USER_DATA` 指定自定义 User Data 目录。
     > Chrome 127+ 的 App-Bound Encryption（v20/APPB）把主密钥锁在浏览器进程内，普通进程无法解，
     > 会自动跳过并提示改用「从文件导入 Cookie」（见下）。
   - 手动方式：设置 `GX_COOKIE="a=1; b=2"` 环境变量，或 Go 侧调 `sniffer.SetCookie(...)` /
     `sniffer.LoadCookiesFromFile(path)` 导入 Netscape 格式 Cookie 文件；也支持
     `SetGlobalHeader("Authorization", ...)` 等任意头。
2. **剧集自动嗅探**：除 `<a>` 锚文本与 JSON 对象外，还支持 JSON-LD（`TVSeries.episode` / `episodeNumber`）、
   `og:video` + `og:title`、页面内嵌播放列表（`{src|url:"xx.m3u8"}`）发现集数，统一去重排序。
3. **DASH/MPD**：识别 `.mpd` 直链，解析 SegmentTemplate（`$Number$`/`$Number%05d$`）/SegmentList，
   选最高码率轨道，并发下载 init + 分片后经 ffmpeg 合并为本地 mp4（与 HLS 链路同构）。
4. **多解析方式自动串联**：无需手动切换，后台按优先级依次尝试，命中即停：
   `直链 → 结构化数据(JSON-LD/og:video/内嵌播放列表) → 页面标签/内联 → 苹果CMS加密 → HLS/DASH清单 → 浏览器渲染兜底`。
   精确策略在前、宽泛正则兜底；绝大多数站点纯 HTTP 即可命中，不用启动 WebView2/无头浏览器。
   解析状态栏显示本次命中方式（如「苹果CMS加密 · 找到 1 个视频源」）。
5. **AI 超分（3D 动漫纹理重建 2×）**：控制条闪光按钮，对已缓存的本地视频逐帧超分，
   生成 1920×1080 超清版后自动切换播放。用 Real-ESRGAN x2（23 层 RRDB），针对 3D 渲染画面
   的光影/材质纹理做重建；**运行时自动检测 CUDA**——有 GPU 走半精度全速推理，无 GPU 降级 CPU
   （慢但可用）。首次使用自动从镜像下载约 64MB 模型（分块 + 断点续传），无需手动准备。
   - **一键安装 AI 运行时**：torch 体积约 1-2GB，无法随 app 内置。缺依赖时按钮变成蓝色
     「一键安装 AI 运行时」，点击后 pip 自动装 `torch + pillow + numpy`（默认清华 PyPI 镜像，
     其 torch wheel 自带 CUDA，N 卡即可吃到 GPU），装完自动接着超分，全程无需命令行。
     想换镜像设 `GX_AI_PIP_INDEX=https://...`；离线/Conda 环境可自行装好后设 `GX_AI_PYTHON`。
   - 仍需本机有 `ffmpeg`/`ffprobe` 并在 PATH（用于解码/编码视频帧）。
   - 指定解释器：`GX_AI_PYTHON=/path/to/python`；指定模型：`VIDPEEK_SR_MODEL=/path/RealESRGAN_x2.pth`。
   - 实现见 `ai_upscale.py`（引擎，`--install-deps`/`--probe`/`--ensure-model`）与 `bridge.go`（进程管理/进度回投/切换播放）。

后续计划：

- Web 端复用：用 `download.Sink` + StreamSaver 做浏览器落盘版本（CORS 取决于站点，需另建 Web 平台）。
