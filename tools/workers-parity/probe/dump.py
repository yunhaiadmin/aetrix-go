"""状态导出（两侧共用）：把 probe 相关终态导成归一化 JSON。

用法：dump.py <out.json>
Env: DATABASE_URL, CEDAR_REF。
归一化：next_retry_at 只记窗口类别；时间戳只记有无。
"""
import json
import os
import sys
from datetime import datetime, timedelta

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/worktrees/cedar-tip"))

from backend.database import SessionLocal  # noqa: E402
from backend.emby_server import models as em  # noqa: E402


def retry_class(v, now):
    if v is None:
        return None
    delta = (v - now).total_seconds()
    if delta <= 0:
        return "past"
    if delta < 3600:
        return "short"
    # 长退避 = 86400 × uniform(0.7, 1.3)，留容差按比例归类
    if 0.65 * 86400 <= delta <= 1.35 * 86400:
        return "long24h"
    return "other:%d" % int(delta)


def main():
    now = datetime.now()
    db = SessionLocal()
    out = {"items": {}, "streams": {}, "segments": {}, "variants": {}}
    for it in db.query(em.MediaItem).order_by(em.MediaItem.id).all():
        out["items"][str(it.id)] = {
            "status": it.probe_status,
            "attempts": it.probe_attempts,
            "last_error": it.probe_last_error,
            "video_codec": it.video_codec,
            "audio_codec": it.audio_codec,
            "width": it.width,
            "height": it.height,
            "bitrate": it.bitrate,
            "size": it.size,
            "duration_ticks": it.duration_ticks,
            "moov_position": it.moov_position,
            "last_probed": it.last_probed_at is not None,
            "claimed": it.probe_claimed_at is not None,
            "retry": retry_class(it.probe_next_retry_at, now),
            "chapters": json.loads(it.chapters_json) if it.chapters_json else None,
        }
        rows = (db.query(em.MediaStream)
                .filter(em.MediaStream.item_id == it.id)
                .order_by(em.MediaStream.stream_index, em.MediaStream.id).all())
        out["streams"][str(it.id)] = [
            [r.stream_index, r.stream_type, r.codec, r.language,
             r.channels, r.bit_rate, r.frame_rate, r.video_range, r.profile,
             r.level, r.pixel_format, r.aspect_ratio, r.bit_depth,
             r.sample_rate, r.channel_layout, r.sample_format,
             r.display_title, r.title, bool(r.is_external)]
            for r in rows]
        segs = (db.query(em.MediaSegment)
                .filter(em.MediaSegment.item_id == it.id)
                .order_by(em.MediaSegment.segment_type,
                          em.MediaSegment.source).all())
        out["segments"][str(it.id)] = [
            [s.segment_type, s.source, s.start_ticks, s.end_ticks,
             bool(s.is_suppressed), s.source_detail] for s in segs]
    for v in db.query(em.VariantAvailability).order_by(
            em.VariantAvailability.variant_key).all():
        out["variants"][v.variant_key] = {
            "status": v.availability_status,
            "failures": v.consecutive_failures,
            "error_kind": v.last_error_kind,
            "has_success": v.last_success_at is not None,
            "has_unavailable_since": v.unavailable_since is not None,
            "has_checked": v.last_checked_at is not None,
        }
    db.close()
    with open(sys.argv[1], "w", encoding="utf-8") as f:
        json.dump(out, f, ensure_ascii=False, indent=1, sort_keys=True)
    print("dumped", sys.argv[1])


if __name__ == "__main__":
    main()
