#!/usr/bin/env python3
"""生成合成 SA JSON（测试专用密钥，非真实凭据）到目标目录。
用法: gen_sa.py <dir> [count=3]"""
import json
import os
import sys

from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric import rsa


def main() -> None:
    outdir = sys.argv[1]
    count = int(sys.argv[2]) if len(sys.argv) > 2 else 3
    os.makedirs(outdir, exist_ok=True)
    for i in range(1, count + 1):
        key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
        pem = key.private_bytes(
            serialization.Encoding.PEM,
            serialization.PrivateFormat.PKCS8,
            serialization.NoEncryption(),
        ).decode()
        doc = {
            "type": "service_account",
            "project_id": "s0-parity",
            "private_key_id": f"kid{i}",
            "private_key": pem,
            "client_email": f"sa{i}@s0-parity.iam.gserviceaccount.com",
            "client_id": str(1000 + i),
            "auth_uri": "https://accounts.google.com/o/oauth2/auth",
            "token_uri": "https://oauth2.googleapis.com/token",
        }
        with open(os.path.join(outdir, f"sa{i}.json"), "w", encoding="utf-8") as f:
            json.dump(doc, f)
    print(f"generated {count} SA files -> {outdir}")


if __name__ == "__main__":
    main()
