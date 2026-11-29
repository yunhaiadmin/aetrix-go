"""生成 episode_still 对拍的确定性媒体夹具。

用法：gen_fixtures.py <media_dir>
产出（全部 640x360，h264+aac，除注明外 60s）：
- bright.mp4    亮场 testsrc2（1/3 处亮 → landed）
- dark.mp4      全黑（1/3 与 1/2 处都黑 → failed「截帧失败」）
- halfdark.mp4  前 25s 黑、后 35s 亮（1/3 处黑、1/2 处亮 → fallback landed）
- short.mp4     20s 亮场（时长 <30s → 固定 10s 取帧 → landed）
- novideo.mp4   纯音频 60s（无视频轨 → failed）
- corrupt.mp4   确定性伪随机字节 256KiB（ffprobe 失败 → failed）
- bench/        基准用亮场小文件 ×N（N 由 BENCH_N 控制，默认 30）
"""
import os
import random
import subprocess
import sys

FFMPEG = os.environ.get("FFMPEG", "ffmpeg")


def run(args):
    subprocess.run([FFMPEG, "-y", "-v", "error"] + args, check=True)


def bright(path, seconds=60):
    run(["-f", "lavfi", "-i",
         f"testsrc2=size=640x360:rate=25:duration={seconds}",
         "-f", "lavfi", "-i", f"sine=frequency=440:duration={seconds}",
         "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac",
         "-shortest", path])


def dark(path, seconds=60):
    run(["-f", "lavfi", "-i",
         f"color=black:size=640x360:rate=25:duration={seconds}",
         "-f", "lavfi", "-i", f"sine=frequency=440:duration={seconds}",
         "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac",
         "-shortest", path])


def halfdark(path):
    run(["-f", "lavfi", "-i",
         "color=black:size=640x360:rate=25:duration=25",
         "-f", "lavfi", "-i",
         "testsrc2=size=640x360:rate=25:duration=35",
         "-filter_complex", "[0:v][1:v]concat=n=2:v=1:a=0[v]",
         "-map", "[v]", "-c:v", "libx264", "-pix_fmt", "yuv420p", path])


def main():
    media = sys.argv[1]
    os.makedirs(media, exist_ok=True)
    bright(os.path.join(media, "bright.mp4"))
    dark(os.path.join(media, "dark.mp4"))
    halfdark(os.path.join(media, "halfdark.mp4"))
    bright(os.path.join(media, "short.mp4"), seconds=20)
    run(["-f", "lavfi", "-i", "sine=frequency=440:duration=60",
         "-c:a", "aac", os.path.join(media, "novideo.mp4")])
    rnd = random.Random(20261130)
    with open(os.path.join(media, "corrupt.mp4"), "wb") as f:
        f.write(bytes(rnd.getrandbits(8) for _ in range(256 * 1024)))
    n = int(os.environ.get("BENCH_N", "30"))
    bench = os.path.join(media, "bench")
    os.makedirs(bench, exist_ok=True)
    src = os.path.join(media, "bright.mp4")
    with open(src, "rb") as f:
        data = f.read()
    for i in range(n):
        with open(os.path.join(bench, f"b{i:03d}.mp4"), "wb") as f:
            f.write(data)
    print("fixtures ready in", media)


if __name__ == "__main__":
    main()
