"""生成合成 SA JSON（测试密钥，非真实凭据）。用法：gen_sa.py <dir>"""
import json
import os
import sys

from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric import rsa


def main():
    out_dir = sys.argv[1]
    os.makedirs(out_dir, exist_ok=True)
    for i in (1, 2):
        key = rsa.generate_private_key(public_exponent=65537, key_size=2048)
        pem = key.private_bytes(
            serialization.Encoding.PEM,
            serialization.PrivateFormat.PKCS8,
            serialization.NoEncryption(),
        ).decode()
        doc = {
            "type": "service_account",
            "project_id": "fixture-project",
            "private_key_id": "fixture-key-%d" % i,
            "private_key": pem,
            "client_email": "fixture-sa-%d@fixture-project.iam.gserviceaccount.com" % i,
            "client_id": "10000000000000000000%d" % i,
            "auth_uri": "https://accounts.google.com/o/oauth2/auth",
            "token_uri": "https://oauth2.googleapis.com/token",
        }
        with open(os.path.join(out_dir, "sa-%d.json" % i), "w") as f:
            json.dump(doc, f)
    print("SA files written to", out_dir)


if __name__ == "__main__":
    main()
