"""生成 probe 对拍的确定性媒体夹具。

用法：gen_fixtures.py <media_dir>
产出：
- plain.mp4    普通单轨 mp4（h264+aac，2s）
- plain2.mp4   同上（兄弟行共用文件用）
- plain3.mp4   同上（残留 probing 回收用）
- multi.mkv    多音轨/字幕轨＋章节（Opening/Main/Ending Credits）
- multi2.mkv   同 multi（suppressed 片段用）
- hole.mkv     EBML 头后大空洞：真实 mkv 内容在头部、尾部零填充到
               24MiB（专验 L-045 头尾/只取头窗不超时）
- corrupt.mkv  确定性伪随机字节（判死路径）
- bench/       基准用小 mp4 ×N（N 由 BENCH_N 控制，默认 120）
"""
import os
import random
import subprocess
import sys

FFMPEG = os.environ.get("FFMPEG", "ffmpeg")


def run(args):
    subprocess.run([FFMPEG, "-y", "-v", "error"] + args, check=True)


def plain_mp4(path, seconds=2):
    run(["-f", "lavfi", "-i", f"testsrc2=size=320x240:rate=25:duration={seconds}",
         "-f", "lavfi", "-i", f"sine=frequency=440:duration={seconds}",
         "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac",
         "-shortest", path])


def multi_mkv2(path, meta_path):
    """video + 2 audio + 1 subtitle(srt 输入) + chapters。"""
    srt = path + ".srt"
    with open(srt, "w", encoding="utf-8") as f:
        f.write("1\n00:00:00,500 --> 00:00:01,500\nHello fixture\n")
    with open(meta_path, "w", encoding="utf-8") as f:
        f.write(";FFMETADATA1\n")
        f.write("[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=2000\ntitle=Opening\n")
        f.write("[CHAPTER]\nTIMEBASE=1/1000\nSTART=2000\nEND=4000\ntitle=Main Part\n")
        f.write("[CHAPTER]\nTIMEBASE=1/1000\nSTART=4000\nEND=6000\ntitle=Ending Credits\n")
    run(["-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25:duration=6",
         "-f", "lavfi", "-i", "sine=frequency=440:duration=6",
         "-f", "lavfi", "-i", "sine=frequency=550:duration=6",
         "-i", srt, "-i", meta_path,
         "-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:s",
         "-map_metadata", "4",
         "-metadata:s:a:0", "language=eng",
         "-metadata:s:a:1", "language=jpn",
         "-metadata:s:s:0", "language=eng",
         "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac",
         "-c:s", "srt", path])
    os.remove(srt)


def main():
    media = sys.argv[1]
    os.makedirs(media, exist_ok=True)
    plain_mp4(os.path.join(media, "plain.mp4"))
    plain_mp4(os.path.join(media, "plain2.mp4"))
    plain_mp4(os.path.join(media, "plain3.mp4"))
    multi_mkv2(os.path.join(media, "multi.mkv"), os.path.join(media, "multi.ffmeta"))
    multi_mkv2(os.path.join(media, "multi2.mkv"), os.path.join(media, "multi2.ffmeta"))
    # hole.mkv：90 秒低码率 mkv（内容集中在头部封装与前段簇），
    # 尾部补零到 24MiB。
    hole = os.path.join(media, "hole.mkv")
    run(["-f", "lavfi", "-i", "testsrc2=size=160x120:rate=5:duration=90",
         "-f", "lavfi", "-i", "sine=frequency=330:duration=90",
         "-c:v", "libx264", "-preset", "veryfast", "-crf", "40",
         "-c:a", "aac", "-b:a", "16k", "-shortest", hole])
    size = os.path.getsize(hole)
    target = 24 * 1024 * 1024
    if size < target:
        with open(hole, "ab") as f:
            f.truncate(target)
    # corrupt.mkv：确定性伪随机字节。
    rnd = random.Random(20261130)
    with open(os.path.join(media, "corrupt.mkv"), "wb") as f:
        f.write(bytes(rnd.getrandbits(8) for _ in range(256 * 1024)))
    # 基准小文件。
    n = int(os.environ.get("BENCH_N", "120"))
    bench = os.path.join(media, "bench")
    os.makedirs(bench, exist_ok=True)
    src = os.path.join(media, "plain.mp4")
    with open(src, "rb") as f:
        data = f.read()
    for i in range(n):
        with open(os.path.join(bench, f"b{i:03d}.mp4"), "wb") as f:
            f.write(data)
    print("fixtures ready in", media)


if __name__ == "__main__":
    main()
