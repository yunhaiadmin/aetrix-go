"""S7 夹具确定性媒体字节。

种子（本地文件）与假上游（挂载腿字节源）必须产出逐字节相同的
内容：按 64KiB 块用 SHA256 链派生伪随机字节，块内容只取决于
块序号，任意区间可独立生成。
"""
import hashlib

BLOCK = 65536


def block_bytes(index: int) -> bytes:
    out = bytearray()
    counter = 0
    seed = f"s7-media-block-{index}".encode()
    while len(out) < BLOCK:
        out.extend(hashlib.sha256(seed + counter.to_bytes(4, "big")).digest())
        counter += 1
    return bytes(out[:BLOCK])


def media_bytes(start: int, end: int) -> bytes:
    """[start, end) 区间的确定性字节（end 可超过总长，调用方截断）。"""
    if end <= start:
        return b""
    out = bytearray()
    blk = start // BLOCK
    while len(out) < end - start:
        out.extend(block_bytes(blk))
        blk += 1
    off = start % BLOCK
    return bytes(out[off:off + (end - start)])


def write_media_file(path: str, size: int) -> str:
    with open(path, "wb") as fh:
        pos = 0
        while pos < size:
            chunk = media_bytes(pos, min(pos + BLOCK, size))
            fh.write(chunk)
            pos += len(chunk)
    return hashlib.sha256(media_bytes(0, size)).hexdigest()
