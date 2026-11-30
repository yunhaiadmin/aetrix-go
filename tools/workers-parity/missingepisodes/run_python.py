"""Run Python audit_once once; write stats to OUT json.
Env: DATABASE_URL, CEDAR_REF, OUT, MISSING_EPISODES_* (defaults below
match the fixture spec; caller env wins).
"""
import json
import os
import sys

os.environ.setdefault("MISSING_EPISODES_ENABLED", "1")
os.environ.setdefault("MISSING_EPISODES_REFRESH_DAYS", "7")
os.environ.setdefault("MISSING_EPISODES_MAX_SERIES_PER_ROUND", "200")
os.environ.setdefault("MISSING_EPISODES_MAX_TMDB_CALLS_PER_ROUND", "400")
os.environ.setdefault("MISSING_EPISODES_ROUND_BUDGET_SEC", "600")
os.environ.setdefault("MISSING_EPISODES_INCLUDE_SPECIALS", "0")
os.environ.setdefault("MISSING_EPISODES_JITTER_SEC", "0")
os.environ.setdefault("MISSING_EPISODES_BUSY_PLAYS_5MIN", "30")
os.environ.setdefault("MISSING_EPISODES_LOAD_RATIO", "10")
os.environ.setdefault("TMDB_API_BASE", "http://127.0.0.1:18721")
os.environ.setdefault("TMDB_API_KEYS", "test-key")
os.environ.setdefault("EMBY_TMDB_CACHE_DIR", "/tmp/missingepisodes-parity/py-tmdb-cache")

sys.path.insert(0, os.environ.get("CEDAR_REF", "/data/home/gate-shell-repo"))

from backend.emby_server.missing_episodes_worker import audit_once

out_path = os.environ.get("OUT", "/tmp/missingepisodes-parity/py-rounds.json")
stats = audit_once()
keep = {k: stats.get(k) for k in (
    "ran", "reason", "checked", "opened", "kept_open", "resolved",
    "clean", "tmdb_skipped", "skipped_no_tmdb", "invalidated",
    "requests_closed", "tmdb_calls", "stopped")}
keep["reason"] = keep["reason"] or ""
keep["stopped"] = keep["stopped"] or ""
print(json.dumps(keep), flush=True)
with open(out_path, "w") as fh:
    json.dump([keep], fh)
print("ROUNDS_SAVED", out_path)
