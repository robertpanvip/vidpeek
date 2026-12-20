#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""VidPeek AI 超分引擎 —— Real-ESRGAN x2，面向 3D 动漫的纹理重建 + 高质量放大。

设计要点
--------
1. 依赖延迟加载：torch/pillow/numpy 用 try 包裹，缺失时 --probe 与 --install-deps
   仍能运行（这是"一键安装"按钮能工作的前提）。torch 体积约 1-2GB 无法随 app 内置，
   改为首次使用时由界面一键 pip 安装；默认清华 PyPI 镜像（其 torch wheel 自带 CUDA，
   用户有 N 卡即可吃到 GPU），可用 GX_AI_PIP_INDEX 覆盖。
2. GPU 自适应：运行时检测 torch.cuda.is_available()，有 GPU 用 CUDA + half 精度 +
   cudnn benchmark 全速推理；无 GPU 自动降级 CPU（慢但可用）。
3. 为什么用通用 x2 模型而非 anime 模型：3D 动漫是渲染画面，有真实光影/材质纹理/
   景深边缘，与赛璐璐平涂的 2D 动画不同。通用模型重建更自然，anime 模型会把 3D
   平滑渐变误强化成线条噪点。
4. 管线：ffmpeg 解码 rgb24 管道 -> RRDBNet 逐帧纹理增强 -> Lanczos 放大到目标分辨率
   -> ffmpeg 编码 + 原音轨直接 copy。不落临时帧，磁盘 IO 只在最终文件。
5. 进度协议（stdout，每条一行，Go 侧扫描解析）：
      PROBE  {json}           --probe 模式的探测结果（含 deps_ok）
      INFO   <text>          说明
      PROGRESS <0-100>       百分比
      DONE   <text>          完成（模型路径或 deps-ready）
      ERROR  <text>          失败（stderr 同步一份）

用法
----
  python3 ai_upscale.py --probe
  python3 ai_upscale.py --install-deps        # 一键安装 torch/pillow/numpy
  python3 ai_upscale.py --ensure-model        # 下载/补齐模型
  python3 ai_upscale.py INPUT OUTPUT [--model PATH] [--scale 2] [--device auto]
"""
from __future__ import annotations

import argparse
import json
import os
import shutil
import subprocess
import sys
from pathlib import Path
from urllib.parse import urlparse

DEFAULT_MODEL = os.environ.get(
    "VIDPEEK_SR_MODEL",
    os.path.join(os.path.expanduser("~"), ".cache", "realesrgan", "RealESRGAN_x2.pth"),
)
MODEL_URL = os.environ.get(
    "VIDPEEK_SR_MODEL_URL",
    "https://hf-mirror.com/ai-forever/Real-ESRGAN/resolve/main/RealESRGAN_x2.pth",
)
MODEL_SIZE = 67061725  # 已知正确大小，用于完整性校验
PIP_INDEX = os.environ.get("GX_AI_PIP_INDEX", "https://pypi.tuna.tsinghua.edu.cn/simple")


def emit(kind: str, text: str) -> None:
    sys.stdout.write(f"{kind} {text}\n")
    sys.stdout.flush()


def fail(msg: str) -> int:
    emit("ERROR", msg)
    sys.stderr.write(msg + "\n")
    sys.stderr.flush()
    return 2


# ---------------------------------------------------------------------------
# 依赖延迟加载：缺 torch 时仅 --probe / --install-deps 可用，绝不整体崩溃
# ---------------------------------------------------------------------------
try:
    import torch  # noqa: E402
    import torch.nn as nn  # noqa: E402
    import torch.nn.functional as F  # noqa: E402
    import numpy as np  # noqa: E402
    from PIL import Image  # noqa: E402

    _RUNTIME_OK = True
    _RUNTIME_ERR = ""
except Exception as _e:  # pragma: no cover
    torch = nn = F = np = Image = None  # type: ignore
    _RUNTIME_OK = False
    _RUNTIME_ERR = str(_e)


# ---------------------------------------------------------------------------
# RRDBNet —— 与权重严格对应的结构（12 通道输入 = pixel_unshuffle(r=2)，23 层 RRDB）
# 仅依赖齐全时定义；缺依赖时这些类不存在，但 probe/install 模式用不到。
# ---------------------------------------------------------------------------
if _RUNTIME_OK:

    class ResidualDenseBlock(nn.Module):
        def __init__(self, nf=64, gc=32):
            super().__init__()
            self.conv1 = nn.Conv2d(nf, gc, 3, 1, 1)
            self.conv2 = nn.Conv2d(nf + gc, gc, 3, 1, 1)
            self.conv3 = nn.Conv2d(nf + 2 * gc, gc, 3, 1, 1)
            self.conv4 = nn.Conv2d(nf + 3 * gc, gc, 3, 1, 1)
            self.conv5 = nn.Conv2d(nf + 4 * gc, nf, 3, 1, 1)
            self.lrelu = nn.LeakyReLU(0.2, inplace=True)

        def forward(self, x):
            x1 = self.lrelu(self.conv1(x))
            x2 = self.lrelu(self.conv2(torch.cat((x, x1), 1)))
            x3 = self.lrelu(self.conv3(torch.cat((x, x1, x2), 1)))
            x4 = self.lrelu(self.conv4(torch.cat((x, x1, x2, x3), 1)))
            x5 = self.conv5(torch.cat((x, x1, x2, x3, x4), 1))
            return x5 * 0.2 + x

    class RRDB(nn.Module):
        def __init__(self, nf=64, gc=32):
            super().__init__()
            self.rdb1 = ResidualDenseBlock(nf, gc)
            self.rdb2 = ResidualDenseBlock(nf, gc)
            self.rdb3 = ResidualDenseBlock(nf, gc)

        def forward(self, x):
            out = self.rdb1(x)
            out = self.rdb2(out)
            out = self.rdb3(out)
            return out * 0.2 + x

    class RRDBNet(nn.Module):
        """x2 权重 + pixel_unshuffle 预处理；输出与输入同分辨率的增强结果。"""

        def __init__(self, nf=64, nb=23, gc=32):
            super().__init__()
            self.conv_first = nn.Conv2d(12, nf, 3, 1, 1)  # pixel_unshuffle(2) -> 12ch
            self.body = nn.Sequential(*[RRDB(nf, gc) for _ in range(nb)])
            self.conv_body = nn.Conv2d(nf, nf, 3, 1, 1)
            self.conv_up1 = nn.Conv2d(nf, nf, 3, 1, 1)
            self.conv_up2 = nn.Conv2d(nf, nf, 3, 1, 1)
            self.conv_hr = nn.Conv2d(nf, nf, 3, 1, 1)
            self.conv_last = nn.Conv2d(nf, 3, 3, 1, 1)
            self.lrelu = nn.LeakyReLU(0.2, inplace=True)

        def forward(self, x):
            feat = self.conv_first(F.pixel_unshuffle(x, 2))
            body = self.conv_body(self.body(feat))
            feat = feat + body
            feat = self.lrelu(self.conv_up1(F.interpolate(feat, scale_factor=2, mode="nearest")))
            feat = self.lrelu(self.conv_up2(feat))
            return self.conv_last(self.lrelu(self.conv_hr(feat)))


# ---------------------------------------------------------------------------
# 一键安装：pip 装 torch(自带 CUDA) + pillow + numpy，逐行回投进度
# ---------------------------------------------------------------------------
def install_deps(args) -> int:
    py = sys.executable
    gpu_hint = "检测到 NVIDIA 驱动，将安装带 CUDA 的 torch" if shutil.which("nvidia-smi") else "未检测到 nvidia-smi，将安装通用 torch（有卡仍可能用到 CUDA）"
    emit("INFO", gpu_hint)
    emit("INFO", f"镜像: {PIP_INDEX}")

    cmd = [py, "-m", "pip", "install", "--progress-bar", "off", "-i", PIP_INDEX]
    host = urlparse(PIP_INDEX).hostname
    if host:
        cmd += ["--trusted-host", host]
    cmd += ["torch", "pillow", "numpy"]
    emit("INFO", "安装 AI 运行时（torch 约 1-2GB，首次下载请耐心等待）…")
    emit("PROGRESS", "15")

    try:
        proc = subprocess.Popen(
            cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
            text=True, bufsize=1,
        )
    except Exception as exc:
        return fail(f"无法启动 pip: {exc}")

    assert proc.stdout is not None
    installed = False
    for line in proc.stdout:
        ln = line.strip()
        if not ln:
            continue
        low = ln.lower()
        if low.startswith("collecting torch"):
            emit("INFO", "下载 torch（含 CUDA 支持）…")
            emit("PROGRESS", "35")
        elif low.startswith("collecting"):
            emit("INFO", ln[:180])
        elif "downloading" in low:
            emit("INFO", ln[:180])
        elif low.startswith("installing collected"):
            emit("INFO", "安装依赖包…")
            emit("PROGRESS", "85")
        elif low.startswith("successfully installed") or "requirement already satisfied: torch" in low:
            installed = True
            emit("PROGRESS", "100")
    rc = proc.wait()
    if rc != 0:
        return fail(f"pip 返回 {rc}；可手动运行: {' '.join(cmd)}")
    if not installed:
        emit("PROGRESS", "100")  # 某些 pip 版本安静完成

    # 装完立即验证 import 与 CUDA 状态
    emit("INFO", "验证安装…")
    try:
        verify = subprocess.check_output(
            [py, "-c", "import torch;print(torch.__version__, torch.cuda.is_available())"],
            text=True, stderr=subprocess.STDOUT, timeout=90,
        ).strip()
        emit("INFO", "验证通过: " + verify)
    except Exception as exc:
        return fail("验证失败: " + str(exc)[:200])
    emit("DONE", "deps-ready")
    return 0


# ---------------------------------------------------------------------------
# 环境探测
# ---------------------------------------------------------------------------
def probe(args) -> int:
    info = {
        "python": sys.version.split()[0],
        "torch": None,
        "cuda": False,
        "device": "",
        "vram_gb": 0.0,
        "deps_ok": _RUNTIME_OK,
        "deps_error": _RUNTIME_ERR,
        "model": os.path.isfile(args.model),
        "model_path": args.model,
        "ffmpeg": False,
        "ffprobe": False,
        "error": "",
    }
    if _RUNTIME_OK:
        info["torch"] = torch.__version__
        info["cuda"] = bool(torch.cuda.is_available())
        if info["cuda"]:
            info["device"] = torch.cuda.get_device_name(0)
            info["vram_gb"] = round(torch.cuda.get_device_properties(0).total_memory / 1024 ** 3, 1)
    for tool, key in (("ffmpeg", "ffmpeg"), ("ffprobe", "ffprobe")):
        try:
            subprocess.run([tool, "-version"], stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL, check=True, timeout=5)
            info[key] = True
        except Exception:
            pass
    emit("PROBE", json.dumps(info, ensure_ascii=False))
    return 0


def ensure_model(args) -> int:
    """下载模型到目标路径（分块 Range + 断点续传），供 Go 侧在缺模型时调用。"""
    import urllib.request

    path = args.model
    if os.path.isfile(path):
        size = os.path.getsize(path)
        if size == MODEL_SIZE:
            emit("DONE", path)
            return 0
        emit("INFO", f"已存在但不完整（{size}/{MODEL_SIZE}），续传中…")

    parent = os.path.dirname(path)
    os.makedirs(parent, exist_ok=True)
    chunk = 256 * 1024
    emit("INFO", "从镜像下载 AI 模型（约 64MB，首次使用）…")
    try:
        total = MODEL_SIZE
        req = urllib.request.Request(MODEL_URL, headers={"User-Agent": "VidPeek/1.0"})
        try:
            with urllib.request.urlopen(req, timeout=20) as resp:
                cr = resp.headers.get("Content-Range")
                if cr and "/" in cr:
                    total = int(cr.split("/")[-1])
                elif resp.headers.get("Content-Length"):
                    total = int(resp.headers["Content-Length"])
        except Exception:
            pass

        have = os.path.getsize(path) if os.path.isfile(path) else 0
        mode = "ab" if 0 < have < total else "wb"
        if mode == "wb":
            have = 0
        with open(path, mode) as f:
            pos = have
            while pos < total:
                end = min(pos + chunk - 1, total - 1)
                r = urllib.request.Request(MODEL_URL, headers={
                    "User-Agent": "VidPeek/1.0",
                    "Range": f"bytes={pos}-{end}",
                })
                ok = False
                for attempt in range(4):
                    try:
                        with urllib.request.urlopen(r, timeout=30) as resp:
                            data = resp.read()
                        if not data:
                            raise ValueError("空响应")
                        f.write(data)
                        f.flush()
                        pos += len(data)
                        ok = True
                        break
                    except Exception as exc:
                        emit("INFO", f"分块重试 {attempt+1}: {exc}")
                if not ok:
                    return fail("模型下载失败：多次重试仍无法获取分块")
                emit("PROGRESS", str(int(pos * 100 / total)))
        final = os.path.getsize(path)
        if final != total:
            emit("INFO", f"下载大小 {final} 与预期 {total} 不符，删除重下")
            os.remove(path)
            return fail("模型校验失败，请重试")
        emit("PROGRESS", "100")
        emit("DONE", path)
        return 0
    except Exception as exc:
        return fail(f"模型下载异常: {exc}")


def pick_encoder(ffmpeg: str) -> str:
    """探测可用 H.264 编码器：优先 libx264 > libopenh264 > mpeg4。"""
    try:
        out = subprocess.check_output([ffmpeg, "-hide_banner", "-encoders"],
                                      text=True, stderr=subprocess.DEVNULL)
    except Exception:
        return "libx264"
    for name in ("libx264", "libopenh264", "mpeg4"):
        if name in out:
            return name
    return "libx264"


def read_exact(stream, n: int) -> bytes:
    chunks = []
    left = n
    while left > 0:
        buf = stream.read(left)
        if not buf:
            break
        chunks.append(buf)
        left -= len(buf)
    return b"".join(chunks)


def probe_video(path: str, ffprobe: str):
    out = subprocess.check_output([
        ffprobe, "-v", "error", "-select_streams", "v:0",
        "-show_entries", "stream=width,height,r_frame_rate,nb_frames,duration,codec_name",
        "-show_entries", "format=duration",
        "-of", "json", path,
    ], text=True)
    data = json.loads(out)
    st = data["streams"][0]
    w, h = int(st["width"]), int(st["height"])
    rate = st.get("r_frame_rate", "25/1")
    num, _, den = rate.partition("/")
    try:
        fps = float(num) / (float(den) if den else 1.0)
    except ValueError:
        fps = 25.0
    total = int(st.get("nb_frames") or 0)
    if total <= 0:
        dur = float(st.get("duration") or data.get("format", {}).get("duration") or 0)
        total = int(dur * fps)
    return w, h, fps, max(total, 1)


def upscale(args) -> int:
    if not _RUNTIME_OK:
        return fail("AI 运行时未安装（缺 torch/pillow/numpy）：" + _RUNTIME_ERR +
                    "。请在界面点『一键安装 AI 运行时』")
    src, dst, model = args.input, args.output, args.model
    if not os.path.isfile(src):
        return fail(f"输入文件不存在: {src}")
    if not os.path.isfile(model):
        return fail(f"模型不存在: {model}（先运行 --ensure-model 或设置 VIDPEEK_SR_MODEL）")

    ffmpeg, ffprobe = args.ffmpeg, args.ffprobe
    width, height, fps, total = probe_video(src, ffprobe)
    scale = max(1, int(args.scale))
    out_w, out_h = width * scale, height * scale

    want = args.device
    if want == "auto":
        use_cuda = torch.cuda.is_available()
    elif want in ("cuda", "gpu"):
        use_cuda = torch.cuda.is_available()
        if not use_cuda:
            emit("INFO", "未检测到 CUDA，自动降级 CPU（较慢）")
    else:
        use_cuda = False
    device = torch.device("cuda" if use_cuda else "cpu")
    half = use_cuda
    emit("INFO", f"设备: {'GPU ' + torch.cuda.get_device_name(0) if use_cuda else 'CPU'} · "
                 f"{width}x{height} -> {out_w}x{out_h} · {total} 帧")

    try:
        net = RRDBNet()
        state = torch.load(model, map_location="cpu", weights_only=True)
        net.load_state_dict(state, strict=True)
        net.eval().to(device)
        if half:
            net.half()
        if use_cuda:
            torch.backends.cudnn.benchmark = True
    except Exception as exc:
        return fail(f"模型加载失败: {exc}")
    emit("INFO", "模型就绪，开始逐帧超分…")

    venc = pick_encoder(ffmpeg)
    emit("INFO", f"编码器: {venc}")
    if venc == "libx264":
        vcodec = ["-c:v", "libx264", "-preset", "veryfast", "-crf", "18"]
    elif venc == "libopenh264":
        bitrate = int(out_w * out_h * fps * 0.11 / 1000)
        vcodec = ["-c:v", "libopenh264", "-b:v", f"{bitrate}k"]
    else:
        vcodec = ["-c:v", "mpeg4", "-q:v", "3"]

    dec_cmd = [ffmpeg, "-v", "error", "-i", src, "-an",
               "-f", "rawvideo", "-pix_fmt", "rgb24", "-vsync", "0", "pipe:1"]
    enc_cmd = [
        ffmpeg, "-v", "error",
        "-f", "rawvideo", "-pix_fmt", "rgb24", "-s", f"{out_w}x{out_h}",
        "-r", f"{fps:.6f}", "-i", "pipe:0",
        "-i", src,
        "-map", "0:v:0", "-map", "1:a:0?",
        *vcodec,
        "-pix_fmt", "yuv420p", "-c:a", "copy",
        "-movflags", "+faststart", "-y", dst,
    ]
    try:
        dec = subprocess.Popen(dec_cmd, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    except Exception as exc:
        return fail(f"启动 ffmpeg 解码失败: {exc}")
    try:
        enc = subprocess.Popen(enc_cmd, stdin=subprocess.PIPE, stderr=subprocess.DEVNULL)
    except Exception as exc:
        dec.kill()
        return fail(f"启动 ffmpeg 编码失败: {exc}")

    frame_sz = width * height * 3
    last_pct = -1
    try:
        with torch.inference_mode():
            for idx in range(total):
                raw = read_exact(dec.stdout, frame_sz)
                if len(raw) < frame_sz:
                    break
                arr = np.frombuffer(raw, dtype=np.uint8).reshape(height, width, 3).copy()
                x = torch.from_numpy(arr).permute(2, 0, 1).float().unsqueeze(0) / 255.0
                if half:
                    x = x.half()
                x = x.to(device, non_blocking=True)
                out = net(x)
                out = out.float().clamp(0, 1).squeeze(0).permute(1, 2, 0).cpu().numpy()
                enhanced = Image.fromarray((out * 255).astype(np.uint8), "RGB")
                if scale > 1:
                    enhanced = enhanced.resize((out_w, out_h), Image.LANCZOS)
                enc.stdin.write(enhanced.tobytes())

                pct = int((idx + 1) * 100 / total)
                if pct != last_pct:
                    last_pct = pct
                    emit("PROGRESS", str(pct))
    except BrokenPipeError:
        dec.kill()
        return fail("编码管道中断")
    except Exception as exc:
        dec.kill()
        enc.stdin.close()
        return fail(f"推理失败: {exc}")
    finally:
        try:
            dec.stdout.close()
        except Exception:
            pass
        try:
            enc.stdin.close()
        except Exception:
            pass

    dec.wait()
    enc_rc = enc.wait()
    if enc_rc != 0:
        return fail(f"ffmpeg 编码返回 {enc_rc}")
    if not os.path.isfile(dst) or os.path.getsize(dst) == 0:
        return fail("输出文件为空")
    emit("PROGRESS", "100")
    emit("DONE", dst)
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description="VidPeek AI 超分引擎")
    parser.add_argument("--probe", action="store_true", help="仅探测环境并输出 JSON")
    parser.add_argument("--install-deps", action="store_true", help="一键安装 torch/pillow/numpy")
    parser.add_argument("--ensure-model", action="store_true", help="下载/补齐 AI 模型")
    parser.add_argument("input", nargs="?", default="")
    parser.add_argument("output", nargs="?", default="")
    parser.add_argument("--model", default=DEFAULT_MODEL)
    parser.add_argument("--scale", type=int, default=2)
    parser.add_argument("--device", default="auto", choices=["auto", "cuda", "cpu", "gpu"])
    parser.add_argument("--ffmpeg", default=os.environ.get("VIDPEEK_FFMPEG", "ffmpeg"))
    parser.add_argument("--ffprobe", default=os.environ.get("VIDPEEK_FFPROBE", "ffprobe"))
    args = parser.parse_args()

    if args.probe:
        return probe(args)
    if args.install_deps:
        return install_deps(args)
    if args.ensure_model:
        return ensure_model(args)
    if not args.input or not args.output:
        return fail("需要 INPUT 和 OUTPUT（或用 --probe / --install-deps / --ensure-model）")
    return upscale(args)


if __name__ == "__main__":
    sys.exit(main())
