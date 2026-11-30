"""Create the on-disk fixture media: NFO film dir + blur image copies.
Env: FIXTURE_MEDIA, PY_IMAGE_DIR, GO_IMAGE_DIR.
"""
import base64
import os
import shutil

JPEG = base64.b64decode(
    "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAAMCAgMCAgMDAwMEAwMEBQgFBQQEBQoHBwYIDAoMDAsKCwsNDhIQDQ4RDgsLEBYQERMUFRUVDA8XGBYUGBIUFRT/2wBDAQMEBAUEBQkFBQkUDQsNFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBT/wAARCAAQABADASIAAhEBAxEB/8QAHwAAAQUBAQEBAQEAAAAAAAAAAAECAwQFBgcICQoL/8QAtRAAAgEDAwIEAwUFBAQAAAF9AQIDAAQRBRIhMUEGE1FhByJxFDKBkaEII0KxwRVS0fAkM2JyggkKFhcYGRolJicoKSo0NTY3ODk6Q0RFRkdISUpTVFVWV1hZWmNkZWZnaGlqc3R1dnd4eXqDhIWGh4iJipKTlJWWl5iZmqKjpKWmp6ipqrKztLW2t7i5usLDxMXGx8jJytLT1NXW19jZ2uHi4+Tl5ufo6erx8vP09fb3+Pn6/8QAHwEAAwEBAQEBAQEBAQAAAAAAAAECAwQFBgcICQoL/8QAtREAAgECBAQDBAcFBAQAAQJ3AAECAxEEBSExBhJBUQdhcRMiMoEIFEKRobHBCSMzUvAVYnLRChYkNOEl8RcYGRomJygpKjU2Nzg5OkNERUZHSElKU1RVVldYWVpjZGVmZ2hpanN0dXZ3eHl6goOEhYaHiImKkpOUlZaXmJmaoqOkpaanqKmqsrO0tba3uLm6wsPExcbHyMnK0tPU1dbX2Nna4uPk5ebn6Onq8vP09fb3+Pn6/9oADAMBAAIRAxEAPwD5V8KfCn7n7n9K9m8J/Cn7n7n9K9i8J/Cn7n7n9K9m8KfCn7n7n9K6854w394nw249+D3+x//Z")

NFO = """<?xml version="1.0" encoding="UTF-8"?>
<movie>
  <title>NFO 标题</title>
  <originaltitle>NFO Original</originaltitle>
  <plot>NFO 简介内容</plot>
  <rating>7.5</rating>
  <ratings>
    <rating name="tmdb" max="10" default="true"><value>7.5</value></rating>
  </ratings>
  <year>2020</year>
  <genre>剧情</genre>
  <tmdbid>900009</tmdbid>
  <actor><name>甲</name><role>主角</role><type>Actor</type></actor>
</movie>
"""

SRT = """1
00:00:01,000 --> 00:00:02,000
你好，世界
"""

media = os.environ.get("FIXTURE_MEDIA", "/tmp/enrich-parity/media")
film_dir = os.path.join(media, "nfofilm")
os.makedirs(film_dir, exist_ok=True)
with open(os.path.join(film_dir, "影片.mkv"), "wb") as fh:
    fh.write(b"\x00" * 1024)
with open(os.path.join(film_dir, "影片.nfo"), "w", encoding="utf-8") as fh:
    fh.write(NFO)
with open(os.path.join(film_dir, "影片.chs.srt"), "w", encoding="utf-8") as fh:
    fh.write(SRT)

for env_key in ("PY_IMAGE_DIR", "GO_IMAGE_DIR"):
    root = os.environ.get(env_key)
    if root:
        dst = os.path.join(root, "fixture")
        os.makedirs(dst, exist_ok=True)
        with open(os.path.join(dst, "blur.jpg"), "wb") as fh:
            fh.write(JPEG)
print("MEDIA PREPPED", film_dir)
