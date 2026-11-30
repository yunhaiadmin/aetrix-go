#!/usr/bin/env python3
"""Python 侧驱动（s0mountcreds 双向对拍）。

模式 seal: 用 cedar-stack mount_source_credentials 真模块把样本明文
  密封成 fernet-v1 与 kek-v1 两批样本行，写 samples.json。
模式 open: 读 Go 侧写出的 go_samples.json，逐条 unseal 回明文，
  写 go_opened.json 供 compare.py 与原明文核对。

环境: CEDAR_REF、SECRET_KEY、MOUNT_KEK_DIR（夹具自备，见 rerun.sh）。
"""
import json
import os
import sys
from types import SimpleNamespace

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.emby_server import mount_source_credentials as msc  # noqa: E402

PLAINTEXTS = [
    {"name": "cookie115", "text": "UID=12345; CID=abcdef; SEID=xyz789"},
    {"name": "drive_ref", "text": '{"kind": "drive_sa_ref", "ref": "/opt/rclone-sa"}'},
    {"name": "unicode", "text": "凭据-✓-pässwörd"},
]


def seal() -> None:
    out_path = sys.argv[2]
    samples = []
    for item in PLAINTEXTS:
        sealed, key_id = msc.seal_source_credential(item["text"])
        samples.append({"name": item["name"] + "/fernet", "plaintext": item["text"],
                        "sealed": sealed, "key_id": key_id})
        sealed, key_id = msc.seal_source_credential(item["text"], key_id="testkey")
        samples.append({"name": item["name"] + "/kek", "plaintext": item["text"],
                        "sealed": sealed, "key_id": key_id})
    with open(out_path, "w", encoding="utf-8") as f:
        json.dump(samples, f, ensure_ascii=False, indent=1)
    print(f"python sealed {len(samples)} samples -> {out_path}")


def open_() -> None:
    in_path, out_path = sys.argv[2], sys.argv[3]
    with open(in_path, encoding="utf-8") as f:
        samples = json.load(f)
    opened = {}
    for s in samples:
        row = SimpleNamespace(sealed_credential=s["sealed"], key_id=s["key_id"],
                              status="active")
        opened[s["name"]] = msc.unseal_credential_row(row)
    with open(out_path, "w", encoding="utf-8") as f:
        json.dump(opened, f, ensure_ascii=False, indent=1)
    print(f"python opened {len(opened)} go samples -> {out_path}")


if __name__ == "__main__":
    if sys.argv[1] == "seal":
        seal()
    elif sys.argv[1] == "open":
        open_()
    else:
        raise SystemExit("mode must be seal|open")
