"""What the December 2026 web release is doing in production, from the records.

    docker exec -i svs-kpi-ingest-1 python - < kpi/release_check.py [days]

Read-only; prints counts, never names or addresses. Covers the automatic
first preview, its mail, one-tap pay, and payments from mainland China.
"""
import datetime as dt
import json
import sys
from collections import Counter

sys.path.insert(0, "/app")
from kpi import firestore as F  # noqa: E402

START = dt.datetime(2026, 12, 27, 4, 32, tzinfo=dt.timezone.utc)
c = F.Client()


def rows(col, field):
    out, last = [], None
    while True:
        q = {"from": [{"collectionId": col}], "limit": 300,
             "where": {"fieldFilter": {"field": {"fieldPath": field}, "op": "GREATER_THAN_OR_EQUAL",
                                       "value": {"timestampValue": START.isoformat().replace("+00:00", "Z")}}},
             "orderBy": [{"field": {"fieldPath": field}}, {"field": {"fieldPath": "__name__"}}]}
        if last:
            q["startAt"] = {"values": last, "before": False}
        r = c._request("POST", c.documents + ":runQuery", content=json.dumps({"structuredQuery": q}),
                       headers={"Content-Type": "application/json"})
        r.raise_for_status()
        docs = [i["document"] for i in r.json() if "document" in i]
        out += [F.decode_document(d) for d in docs]
        if len(docs) < 300:
            return out
        last = [docs[-1]["fields"][field], {"referenceValue": docs[-1]["name"]}]


runs = [x for x in rows("conversions_prod", "created_at") if not x.get("sample")]
ups = [x for x in rows("projects_prod", "created_at") if not x.get("sample")]
mails = rows("mails_prod", "claimed_at")
auto = [x for x in runs if x.get("auto_started")]
full = [x for x in runs if x.get("step") == "production"]
china = [x for x in full if (x.get("payment_flow") or "") == "china" or (x.get("current_payment") or {}).get("kind") == "china"
         or "alipay" in json.dumps(x.get("current_payment") or {}, default=str).lower()]
print(f"since {START:%Y-%m-%d %H:%M} UTC, now {dt.datetime.now(dt.timezone.utc):%Y-%m-%d %H:%M}")
print("uploads", len(ups), dict(Counter((x.get("analyze") or {}).get("state") for x in ups)))
print("automatic previews", len(auto), dict(Counter(x["state"] for x in auto)))
print("  their people who started a full video", len({x["uid"] for x in auto} & {x["uid"] for x in full}))
asked = [x["enhance"] for x in ups if x.get("enhance")]
print("sharper copy: asked", len(asked), "answers", dict(Counter(e.get("choice") or "none" for e in asked)),
      "made", dict(Counter((e.get("state"), e.get("short_side")) for e in asked if e.get("job_id"))),
      f"cost ${sum(e.get('cost_usd') or 0 for e in asked):.2f}")
for x in ups:
    if (x.get("enhance") or {}).get("state") == "failed":
        print("  look at", x["_id"], "sharper copy", str(x["enhance"].get("error"))[:160])
print("preview-ready mails", dict(Counter(m.get("outcome") for m in mails if m.get("kind") == "PR")))
print("full videos", len(full), dict(Counter(x["state"] for x in full)))
print("mainland China payments started", len(china), dict(Counter(x["state"] for x in china)))
for x in auto + full:
    if x["state"] in ("failed", "canceled"):
        print("  look at", x["_id"], x.get("step"), x["state"], str((x.get("error") or {}).get("message"))[:120])
