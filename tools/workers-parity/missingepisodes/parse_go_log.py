"""Parse a Go worker slog log: extract the round-stats line.
Usage: parse_go_log.py <logfile> <outjson> <msg> <fields_csv>
- "<msg>" line -> {"ran": True, "reason": "", <fields>} (missing fields = 0)
- "<msg> yielded" line -> {"ran": False, "reason": <reason>, <fields=0>}
- "<msg> failed" line -> exit 1
Writes [stats] to outjson. Exits 1 if no round/yielded line found.
"""
import json
import sys

logfile, out_path, msg, fields_csv = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4]
fields = [f for f in fields_csv.split(",") if f]
found = None
yielded = None
failed = None
with open(logfile) as fh:
    for line in fh:
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            d = json.loads(line)
        except ValueError:
            continue
        if d.get("msg") == msg:
            found = d
        elif d.get("msg") == msg + " yielded":
            yielded = d
        elif d.get("msg") == msg + " failed":
            failed = d
if found is None and yielded is None:
    print("NO ROUND LOG LINE msg=%r failed=%r" % (msg, failed), file=sys.stderr)
    try:
        print(open(logfile).read()[-4000:], file=sys.stderr)
    except OSError:
        pass
    sys.exit(1)
stats = {f: 0 for f in fields}
if found is not None:
    stats.update({"ran": True, "reason": ""})
    for f in fields:
        if f in found:
            stats[f] = found[f]
else:
    stats.update({"ran": False, "reason": yielded.get("reason", "")})
with open(out_path, "w") as fh:
    json.dump([stats], fh)
print(json.dumps([stats]))
print("ROUNDS_SAVED", out_path)
