#!/bin/bash
# 图片对拍：原图字节级比对、条件请求、协商与错误形状。
OLD=http://127.0.0.1:18090
NEW=http://127.0.0.1:18082
TOK="X-Emby-Token: parity-token-a"
M1=2b6f98ddcd09b8a473256990ce88293a
M3=1cb44dd18391012e23d8c553b2a33d7e
S1=520644832bebd18d24ca0a5883864871
PASS=0; FAIL=0
chk() { # name expected_old expected_new desc
  if [ "$2" = "$3" ]; then PASS=$((PASS+1)); echo "PASS $1";
  else FAIL=$((FAIL+1)); echo "FAIL $1: old=$2 new=$3"; fi
}
body_hash() { curl -s "$1" ${2:+-H "$2"} | sha256sum | cut -d' ' -f1; }
code() { curl -s -o /dev/null -w "%{http_code}" "$1" ${2:+-H "$2"}; }

# 1. 条目 Primary 原图（本地图床文件直出，字节应一致）
chk poster-bytes "$(body_hash $OLD/emby/Items/$M1/Images/Primary "$TOK")" "$(body_hash $NEW/emby/Items/$M1/Images/Primary "$TOK")"
# 2. Backdrop 原图
chk backdrop-bytes "$(body_hash $OLD/emby/Items/$M1/Images/Backdrop "$TOK")" "$(body_hash $NEW/emby/Items/$M1/Images/Backdrop "$TOK")"
# 3. 剧集海报（episode 回退 series 图链：EP1 自身无图 → series 海报）
EP1=97661154a5d5ce589e934823f80a318c
chk episode-fallback-bytes "$(body_hash $OLD/emby/Items/$EP1/Images/Primary "$TOK")" "$(body_hash $NEW/emby/Items/$EP1/Images/Primary "$TOK")"
# 4. 人物头像（已落盘文件）
chk person-bytes "$(body_hash $OLD/emby/Persons/%E6%BC%94%E5%91%98%E7%94%B2/Images/Primary "$TOK")" "$(body_hash $NEW/emby/Persons/%E6%BC%94%E5%91%98%E7%94%B2/Images/Primary "$TOK")"
# 5. Items/{personId}/Images/Primary 数字 id 入口
chk person-by-itemid "$(body_hash $OLD/emby/Items/1/Images/Primary "$TOK")" "$(body_hash $NEW/emby/Items/1/Images/Primary "$TOK")"
# 6. 条件请求：先取 ETag 再 If-None-Match → 304
ETAG_OLD=$(curl -s -D - -o /dev/null -H "$TOK" $OLD/emby/Items/$M1/Images/Primary | grep -i '^etag:' | tr -d '\r' | cut -d' ' -f2)
ETAG_NEW=$(curl -s -D - -o /dev/null -H "$TOK" $NEW/emby/Items/$M1/Images/Primary | grep -i '^etag:' | tr -d '\r' | cut -d' ' -f2)
chk etag-value "$ETAG_OLD" "$ETAG_NEW"
C_OLD=$(curl -s -o /dev/null -w "%{http_code}" -H "$TOK" -H "If-None-Match: $ETAG_OLD" $OLD/emby/Items/$M1/Images/Primary)
C_NEW=$(curl -s -o /dev/null -w "%{http_code}" -H "$TOK" -H "If-None-Match: $ETAG_NEW" $NEW/emby/Items/$M1/Images/Primary)
chk inm-304-code "$C_OLD" "$C_NEW"
# 7. 无图条目 → 404 同文案
chk missing-image-code "$(code $OLD/emby/Items/$M3/Images/Primary "$TOK")" "$(code $NEW/emby/Items/$M3/Images/Primary "$TOK")"
chk missing-image-body "$(curl -s -H "$TOK" $OLD/emby/Items/$M3/Images/Primary)" "$(curl -s -H "$TOK" $NEW/emby/Items/$M3/Images/Primary)"
# 8. 匿名访问公开库 Primary → 200 且字节同
chk anon-poster-code "$(code $OLD/emby/Items/$M1/Images/Primary)" "$(code $NEW/emby/Items/$M1/Images/Primary)"
chk anon-poster-bytes "$(body_hash $OLD/emby/Items/$M1/Images/Primary)" "$(body_hash $NEW/emby/Items/$M1/Images/Primary)"
# 9. 匿名访问 Art（非 Primary/Backdrop）→ 两边同码（Python 收敛 404）
chk anon-art-code "$(code $OLD/emby/Items/$M1/Images/Art)" "$(code $NEW/emby/Items/$M1/Images/Art)"
# 10. 库封面缺失（无 cover_path 的真实库）→ Views 派生不涉及；条目图 404 形状
chk badtype-code "$(code $OLD/emby/Items/$M1/Images/Banner "$TOK")" "$(code $NEW/emby/Items/$M1/Images/Banner "$TOK")"
# 11. 缩放变体：状态码/Content-Type/解码宽高（编码器不同，字节不比）
# 11a. 人命名源图：is_thumb_variant 不命中 → 两边都回原图尺寸
curl -s -H "$TOK" "$OLD/emby/Items/$M1/Images/Primary?maxWidth=320" -o /tmp/pv-old.bin
curl -s -H "$TOK" "$NEW/emby/Items/$M1/Images/Primary?maxWidth=320" -o /tmp/pv-new.bin
DIM_OLD=$(/data/home/smoke-venv/bin/python -c "from PIL import Image; im=Image.open('/tmp/pv-old.bin'); print(im.size, im.format)")
DIM_NEW=$(/data/home/smoke-venv/bin/python -c "from PIL import Image; im=Image.open('/tmp/pv-new.bin'); print(im.size, im.format)")
chk variant-named-src "$DIM_OLD" "$DIM_NEW"
# 11b. 摘要名源图（人物图已落盘）：两边都出吸附档变体（100 → 160）
curl -s -H "$TOK" "$OLD/emby/Persons/%E6%BC%94%E5%91%98%E7%94%B2/Images/Primary?maxWidth=100" -o /tmp/pv2-old.bin
curl -s -H "$TOK" "$NEW/emby/Persons/%E6%BC%94%E5%91%98%E7%94%B2/Images/Primary?maxWidth=100" -o /tmp/pv2-new.bin
DIM2_OLD=$(/data/home/smoke-venv/bin/python -c "from PIL import Image; im=Image.open('/tmp/pv2-old.bin'); print(im.size, im.format)")
DIM2_NEW=$(/data/home/smoke-venv/bin/python -c "from PIL import Image; im=Image.open('/tmp/pv2-new.bin'); print(im.size, im.format)")
chk variant-digest-src "$DIM2_OLD" "$DIM2_NEW"
# 12. Range 请求
R_OLD=$(curl -s -o /dev/null -w "%{http_code}" -H "$TOK" -H "Range: bytes=0-99" $OLD/emby/Items/$M1/Images/Primary)
R_NEW=$(curl -s -o /dev/null -w "%{http_code}" -H "$TOK" -H "Range: bytes=0-99" $NEW/emby/Items/$M1/Images/Primary)
chk range-code "$R_OLD" "$R_NEW"
# 13. 动态库封面·有 cover_path（文件直出；生产差异 1 的同形——生产是
# 部署 env 漏 EMBY_IMAGE_DIR 致 Go 侧 404，夹具 env 齐全时两边应一致）
DYNCOVER=paritylibdyncover0000000000003
chk dyn-cover-code "$(code $OLD/emby/Items/$DYNCOVER/Images/Primary "$TOK")" "$(code $NEW/emby/Items/$DYNCOVER/Images/Primary "$TOK")"
chk dyn-cover-bytes "$(body_hash $OLD/emby/Items/$DYNCOVER/Images/Primary "$TOK")" "$(body_hash $NEW/emby/Items/$DYNCOVER/Images/Primary "$TOK")"
# 14. 动态库封面·派生借图（无 cover_path：当前代 rank 首个有海报成员）
DYNDERIVE=paritylibdynderive000000000004
chk dyn-derive-code "$(code $OLD/emby/Items/$DYNDERIVE/Images/Primary "$TOK")" "$(code $NEW/emby/Items/$DYNDERIVE/Images/Primary "$TOK")"
chk dyn-derive-bytes "$(body_hash $OLD/emby/Items/$DYNDERIVE/Images/Primary "$TOK")" "$(body_hash $NEW/emby/Items/$DYNDERIVE/Images/Primary "$TOK")"
# 借到的应是被借条目（dn2）自身的 Primary（同侧自洽校验）
DN2=$(python3 -c "import hashlib;print(hashlib.md5('rb:item:/mnt/media/movies/dyn-borrow.mkv'.encode()).hexdigest())")
chk dyn-derive-is-borrowed "$(body_hash $OLD/emby/Items/$DYNDERIVE/Images/Primary "$TOK")" "$(body_hash $OLD/emby/Items/$DN2/Images/Primary "$TOK")"
# 15. 动态库封面·空库 → SVG 占位字节
DYNEMPTY=paritylibdynempty0000000000005
chk dyn-svg-code "$(code $OLD/emby/Items/$DYNEMPTY/Images/Primary "$TOK")" "$(code $NEW/emby/Items/$DYNEMPTY/Images/Primary "$TOK")"
chk dyn-svg-bytes "$(body_hash $OLD/emby/Items/$DYNEMPTY/Images/Primary "$TOK")" "$(body_hash $NEW/emby/Items/$DYNEMPTY/Images/Primary "$TOK")"
# 16. 人物图·WebP 兄弟落盘形态（演员丙：源图只落 .webp 兄弟文件）
chk person-webp-sibling "$(body_hash $OLD/emby/Persons/%E6%BC%94%E5%91%98%E4%B8%99/Images/Primary "$TOK")" "$(body_hash $NEW/emby/Persons/%E6%BC%94%E5%91%98%E4%B8%99/Images/Primary "$TOK")"
echo "IMAGE-PARITY pass=$PASS fail=$FAIL"
