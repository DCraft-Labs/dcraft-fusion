"""Checks an export of the evidence ledger, or an erasure certificate, without our product.

    python check_ledger.py ledger.jsonl [copy.json ...] [public-keys.json]     (with keys: pip install cryptography)
    python check_ledger.py certificate.json public-keys.json     (needs: pip install cryptography)

Needs only Python. How an entry's hash is made, so that you can write this yourself:
SHA-256 (hex) of the UTF-8 text of the JSON list [chain_id, seq, at, actor, kind, subject, body, prev_hash],
written without spaces and without escaping letters outside ASCII. ``body`` is a text, exactly as exported.
The first entry has 64 zeros as prev_hash; every other entry has the hash of the entry before.
A copy is an object from the customer's own bucket: its seq and hash must be in the export. Give the
public keys too, saved from /api/v1/public/signing-keys, or nobody has checked that the copies are real.
"""
import base64
import hashlib
import json
import sys


def text(value):
    return json.dumps(value, sort_keys=True, separators=(",", ":"), ensure_ascii=False)


def ledger(lines, copies, keys):
    head, wanted, before, count = json.loads(lines[0]), {}, "0" * 64, 0
    for c in copies:
        if c.get("format") != "evidence-anchor/1" or c.get("chain_id") != head["chain_id"]:
            return "WRONG: a file is not a copy of this ledger"
        if keys is not None and not certificate(dict(c), keys).startswith("OK"):
            return f"WRONG: the copy of entry {c['seq']} was not signed by one of the keys"
        if wanted.setdefault(c["seq"], c["hash"]) != c["hash"]:
            return f"WRONG: two copies of entry {c['seq']} have different hashes"
    for line in lines[1:]:
        e = json.loads(line)
        made = hashlib.sha256(text([head["chain_id"], e["seq"], e["at"], e["actor"], e["kind"], e["subject"], e["body"], e["prev_hash"]]).encode()).hexdigest()
        if e["seq"] != count + 1 or e["prev_hash"] != before or e["hash"] != made:
            return f"WRONG: entry {count + 1} was changed, or is missing"
        if wanted.pop(e["seq"], made) != made:
            return f"WRONG: entry {e['seq']} has another hash than the copy in the bucket"
        before, count = made, count + 1
    if count != head["entries"] or before != head["hash"]:
        return f"WRONG: the export ends after entry {count}, but should have {head['entries']}"
    if wanted:
        return f"WRONG: entry {min(wanted)} is in the bucket, but not in the export"
    return f"OK: {count} entries, {len(copies)} copies" + ("" if keys is not None or not copies else ", whose signatures were not checked")


def certificate(document, keys):
    from cryptography.exceptions import InvalidSignature
    from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PublicKey
    signature = document.pop("signature", None) or {"key_id": None}
    key = next((k for k in keys if k["key_id"] == signature["key_id"]), None)
    if key is None:
        return "WRONG: signed with a key that is not in the list"
    try:
        Ed25519PublicKey.from_public_bytes(base64.b64decode(key["public_key"])).verify(base64.b64decode(signature["value"]), text(document).encode())
    except InvalidSignature:
        return "WRONG: changed after it was signed"
    return "OK: signed by key " + key["key_id"]


def main(args):
    read = [open(name, encoding="utf-8").read() for name in args]
    first = json.loads(read[0].splitlines()[0]) if read[0].startswith('{"format":"evidence-ledger/1"') else None
    rest = [json.loads(r) for r in read[1:]]
    keys = next((r for r in rest if isinstance(r, list)), None)
    answer = ledger(read[0].splitlines(), [r for r in rest if isinstance(r, dict)], keys) if first else certificate(json.loads(read[0]), keys or [])
    print(answer)
    return 0 if answer.startswith("OK") else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]) if len(sys.argv) > 1 else print(__doc__))
