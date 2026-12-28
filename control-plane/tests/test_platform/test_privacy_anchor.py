"""Copies of the ledger's hash, the export and the signature. The bucket tests need an S3 that may be changed:
PLATFORM_TEST_S3='{"endpoint": "http://127.0.0.1:29000", "access_key": "...", "secret_key": "..."}'"""
import json
import os
import subprocess
import sys
import uuid

import pytest
from sqlalchemy import text

from app.models.platform import EvidenceHead
from app.models.system import Alert
from app.services.platform import check_ledger, evidence, privacy_anchor, privacy_sign
from app.services.platform.privacy_models import EvidenceAnchor, InstallationKey
from app.utils.crypto import encrypt_secret


def fill(db, bank, n=5):
    for i in range(n):
        evidence.append(db, bank_id=bank, actor="user:1", kind="erasure", subject=f"r{i}", body={"action": "größer", "rows": i})


def forge(db, bank, seq):
    """What somebody with full access to the database can do: rewrite an entry and every hash after it."""
    chain = evidence.chain_of(bank)
    db.execute(text("UPDATE evidence SET body = :b WHERE chain_id = :c AND seq = :s"), {"b": '{"rows":999}', "c": chain, "s": seq})
    db.expire_all()
    from app.models.platform import Evidence
    prev = evidence.GENESIS
    for row in db.query(Evidence).filter(Evidence.chain_id == chain).order_by(Evidence.seq).all():
        made = evidence.entry_hash(chain, row.seq, row.at, row.actor, row.kind, row.subject, row.body, prev)
        db.execute(text("UPDATE evidence SET prev_hash = :p, hash = :h WHERE chain_id = :c AND seq = :s"), {"p": prev, "h": made, "c": chain, "s": row.seq})
        prev = made
    db.query(EvidenceHead).filter_by(chain_id=chain).update({"hash": prev})
    db.expire_all()


def test_signature(db):
    signed = privacy_sign.signed(db, {"b": 1, "a": "ü", "at": uuid.uuid4()})
    assert privacy_sign.check(db, json.loads(json.dumps(signed)))["valid"]
    assert privacy_sign.signed(db, {})["signature"]["key_id"] == signed["signature"]["key_id"]
    for changed in ({**signed, "b": 2}, {**signed, "c": 1}, {**signed, "signature": None}, {**signed, "signature": {**signed["signature"], "value": "x"}},
                    {**signed, "signature": {**signed["signature"], "key_id": "other"}}):
        assert not privacy_sign.check(db, changed)["valid"]
    row = db.query(InstallationKey).one()
    assert row.private_encrypted not in str(privacy_sign.public_keys(db))


def run(tmp_path, *files):
    names = []
    for i, content in enumerate(files):
        names.append(tmp_path / f"{i}.json")
        names[-1].write_text(content, encoding="utf-8")
    done = subprocess.run([sys.executable, "-I", check_ledger.__file__, *map(str, names)], capture_output=True, text=True)
    assert not done.stderr, done.stderr
    return done.returncode, done.stdout


def test_a_third_party_can_check_the_export(db, world, tmp_path):
    fill(db, world.bank)
    export = "".join(privacy_anchor.export(db, world.bank))
    lines = export.splitlines()
    head = db.query(EvidenceHead).filter_by(chain_id=world.bank).one()
    whole = {"format": privacy_anchor.FORMAT, "chain_id": str(world.bank), "seq": head.seq, "hash": head.hash}
    copy = json.dumps(whole)
    assert run(tmp_path, export, copy) == (0, "OK: 5 entries, 1 copies, whose signatures were not checked\n")
    real, keys = json.dumps(privacy_sign.signed(db, whole)), json.dumps(privacy_sign.public_keys(db), default=str)
    assert run(tmp_path, export, real, keys) == (0, "OK: 5 entries, 1 copies\n")
    assert "not signed" in run(tmp_path, export, copy, keys)[1]
    assert "two copies of entry 5" in run(tmp_path, export, json.dumps({**whole, "hash": "0" * 64}), copy)[1]
    assert "not a copy of this ledger" in run(tmp_path, export, json.dumps({**whole, "chain_id": str(uuid.uuid4())}))[1]
    assert "entry 3 was changed" in run(tmp_path, export.replace('\\"rows\\":2', '\\"rows\\":3'))[1]
    assert "entry 2" in run(tmp_path, "\n".join(lines[:2] + lines[3:]))[1]
    assert "ends after entry 4" in run(tmp_path, "\n".join(lines[:-1]))[1]
    forge(db, world.bank, 2)
    forged = "".join(privacy_anchor.export(db, world.bank))
    assert run(tmp_path, forged)[0] == 0  # by itself it looks right
    assert "entry 5 has another hash" in run(tmp_path, forged, copy)[1]

    signed = privacy_sign.signed(db, {"status": "completed", "who": "ü"})
    keys = json.dumps(privacy_sign.public_keys(db), default=str)
    assert run(tmp_path, json.dumps(signed), keys)[1].startswith("OK: signed by key")
    assert "changed after" in run(tmp_path, json.dumps({**signed, "status": "failed"}), keys)[1]


@pytest.fixture
def bucket(world):
    raw = os.getenv("PLATFORM_TEST_S3")
    if not raw:
        pytest.skip("PLATFORM_TEST_S3 is not set")
    s3 = json.loads(raw)
    a = EvidenceAnchor(bank_id=world.bank, bucket=f"t-{uuid.uuid4().hex}", prefix="/evidence/", endpoint=s3["endpoint"], access_key=s3["access_key"],
                       secret_encrypted=encrypt_secret(s3["secret_key"]), lock_days=0, every_minutes=60, enabled=True, written_seq=0)
    world.add(a)
    privacy_anchor.client(a).create_bucket(Bucket=a.bucket, ObjectLockEnabledForBucket=True)
    return a


def test_a_rewritten_ledger_is_noticed(db, world, bucket):
    assert privacy_anchor.write(db, bucket) == 0  # nothing to copy yet
    fill(db, world.bank, 3)
    assert privacy_anchor.write_due(db) == 1 and privacy_anchor.write_due(db) == 0
    fill(db, world.bank, 4)
    assert privacy_anchor.write(db, bucket) == 7
    assert privacy_anchor.compare(db, bucket) == {"ok": True, "entries": 7, "copies": 2, "first_bad_seq": None, "reason": None}
    forge(db, world.bank, 5)
    assert evidence.verify(db, world.bank)["ok"]
    found = privacy_anchor.compare(db, bucket)
    assert not found["ok"] and found["first_bad_seq"] == 7
    forge(db, world.bank, 2)
    assert privacy_anchor.compare(db, bucket)["first_bad_seq"] == 3


def test_missing_and_strange_copies(db, world, bucket):
    fill(db, world.bank)
    privacy_anchor.write(db, bucket)
    s3 = privacy_anchor.client(bucket)
    folder = f"evidence/{world.bank}/"
    s3.put_object(Bucket=bucket.bucket, Key=folder + "zzz.json", Body=b"[]")
    assert "not a copy" in privacy_anchor.compare(db, bucket)["reason"]
    s3.delete_object(Bucket=bucket.bucket, Key=folder + "zzz.json")
    for o in s3.list_objects_v2(Bucket=bucket.bucket)["Contents"]:
        s3.delete_object(Bucket=bucket.bucket, Key=o["Key"])
    assert "missing in the bucket" in privacy_anchor.compare(db, bucket)["reason"]


def test_locked_copies_cannot_be_deleted(db, world, bucket):
    fill(db, world.bank)
    assert privacy_anchor.can_lock(bucket)
    bucket.lock_days = 1
    privacy_anchor.write(db, bucket)
    s3 = privacy_anchor.client(bucket)
    version = s3.list_object_versions(Bucket=bucket.bucket)["Versions"][0]
    with pytest.raises(Exception, match="WORM|lock|AccessDenied"):
        s3.delete_object(Bucket=bucket.bucket, Key=version["Key"], VersionId=version["VersionId"])


def test_one_alert_until_it_works_again(db, world, bucket):
    fill(db, world.bank)
    good, bucket.bucket = bucket.bucket, "no-such-bucket"
    for _ in range(3):
        bucket.tried_at = None
        privacy_anchor.write_due(db)
    assert db.query(Alert).filter_by(alert_type=privacy_anchor.ALERT).count() == 1 and "NoSuchBucket" in bucket.error
    bucket.bucket, bucket.tried_at = good, None
    assert privacy_anchor.write_due(db) == 1 and bucket.error is None


def cut(db, bank, keep):
    """What the finding showed: the last entries are gone and the head is set back, so the rest looks right."""
    from app.models.platform import Evidence
    chain = evidence.chain_of(bank)
    db.query(Evidence).filter(Evidence.chain_id == chain, Evidence.seq > keep).delete()
    last = db.query(Evidence.hash).filter(Evidence.chain_id == chain, Evidence.seq == keep).scalar()
    db.query(EvidenceHead).filter_by(chain_id=chain).update({"seq": keep, "hash": last})
    db.expire_all()


@pytest.mark.parametrize("change", ["cut", "forged", "one entry", "all copies gone"])
def test_a_changed_ledger_gets_no_new_copy(db, world, bucket, change):
    fill(db, world.bank)
    assert privacy_anchor.write(db, bucket) == 5
    fill(db, world.bank, 2)
    if change == "cut":
        cut(db, world.bank, 3)
        assert evidence.verify(db, world.bank)["ok"]
        fill(db, world.bank, 4)  # it even grew past the copy again
    elif change == "forged":
        forge(db, world.bank, 2)
    elif change == "one entry":
        db.execute(text("UPDATE evidence SET body = '{}' WHERE chain_id = :c AND seq = 6"), {"c": world.bank})
        db.expire_all()
    else:
        s3 = privacy_anchor.client(bucket)
        for o in s3.list_objects_v2(Bucket=bucket.bucket)["Contents"]:
            s3.delete_object(Bucket=bucket.bucket, Key=o["Key"])
    for _ in range(3):
        bucket.tried_at = None
        assert privacy_anchor.write_due(db) == 0
    assert db.query(Alert).filter_by(alert_type=privacy_anchor.ALERT_CHANGED).count() == 1 and bucket.error


def test_a_bucket_is_not_left_when_the_ledger_was_cut(db, world, bucket, api):
    fill(db, world.bank)
    privacy_anchor.write(db, bucket)
    db.commit()
    s3 = json.loads(os.environ["PLATFORM_TEST_S3"])
    other = {"bucket": bucket.bucket, "prefix": "new", "endpoint": s3["endpoint"], "access_key": s3["access_key"], "secret_key": s3["secret_key"]}
    assert api.approves("PUT", "/privacy/ledger-copy", json=other).json()["written_seq"] == 6
    cut(db, world.bank, 3)
    db.commit()
    assert api.approves("PUT", "/privacy/ledger-copy", json={**other, "prefix": "third"}).status_code == 409


def test_the_ledger_only_grows(db, world):
    fill(db, world.bank, 2)
    with pytest.raises(Exception, match="append-only"), db.begin_nested():
        db.execute(text("SELECT evidence_add(:c, 2, now(), 'a', 'k', 's', '{}', 'x', 'y')"), {"c": world.bank})
    assert evidence.verify(db, world.bank) == {"ok": True, "entries": 2, "first_bad_seq": None}
