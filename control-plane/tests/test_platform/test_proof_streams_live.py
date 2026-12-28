"""Comparisons of Kafka topics and of files with their copies: the real connect service, lakeops and stores, see test_proof_live.

"source" of PROOF_LIVE_TEST is one of
{"kind": "kafka", "settings": {"brokers": …}, "rpk": ["docker", "exec", "-i", "<Redpanda>", "rpk"]}
{"kind": "files_s3", "settings": {"endpoint": …, "bucket": …, "access_key_id": …, "secret_access_key": …}}
The store must be ClickHouse. The topic proof_people, or the files proof/*.csv of the bucket, are replaced.
"""
import json
import subprocess

import pytest

from tests.test_platform import test_proof_live as live
from tests.test_platform.test_proof_live import LIVE, ROWS, Path, migrated, running, until  # noqa: F401 (fixtures)

pytestmark = live.pytestmark
SPOIL = ("ALTER TABLE {t} DELETE WHERE toString({id}) IN ('7', '8') SETTINGS mutations_sync = 2",
         "ALTER TABLE {t} UPDATE {amount} = 1 WHERE toString({id}) = '9' SETTINGS mutations_sync = 2",
         "INSERT INTO {t} ({id}, {mail}) VALUES ('9001', 'nobody@example.test')")


class Topic:
    schema, table, extra = "kafka", "proof_people", {"topics": "proof_people", "tls": False}
    keeps = False

    def name(self, column):
        return "_key" if column == "id" else column

    def rpk(self, *args, text=None):
        done = subprocess.run([*LIVE["source"]["rpk"], "topic", *args], input=text, text=True, capture_output=True, timeout=60)
        assert done.returncode == 0, done.stderr[-1000:]

    def make(self, policy="compact"):
        subprocess.run([*LIVE["source"]["rpk"], "topic", "delete", self.table], capture_output=True, timeout=60)
        self.rpk("create", self.table, "-p", "3", "-c", f"cleanup.policy={policy}")
        self.send(*((i, self.row(i)) for i in range(1, ROWS + 3)))
        self.send((5, self.row(5, amount=99)), (6, self.row(6, mail="new@example.test")))  # a key can come several times
        self.rpk("produce", self.table, "-k", "301", "--tombstone", "-f", "%v\n", text="\n")
        self.rpk("produce", self.table, "-k", "302", "--tombstone", "-f", "%v\n", text="\n")

    def row(self, i, **other):
        return {"mail": f"p{i}@example.test", "amount": i + 0.25, "at": "2026-12-01T10:00:00Z", "secret": f"secret{i}", **other}

    def send(self, *rows):
        self.rpk("produce", self.table, "-f", "%k %v\n", text="".join(f"{k} {json.dumps(v)}\n" for k, v in rows))

    def busy(self):
        pass


class Files:
    keeps = True  # rows of a file that was removed stay in the copy
    schema, table = "files", "proof_people"
    extra = {"tables": "proof_people = proof/*.csv", "key_fields": "proof_people: id", "column_types": "proof_people: id long, amount decimal(12,2)", "every_seconds": 10, "sign_in": "access key"}

    def name(self, column):
        return column

    def make(self):
        self.put("one", *((i, f"p{i}@example.test", f"{i}.25") for i in range(1, 201)))
        self.put("two", *((i, f"p{i}@example.test", f"{i}.25") for i in range(190, ROWS + 1)), (5, "new@example.test", "99.00"))  # keys in both files

    def put(self, name, *rows):
        import boto3
        s = LIVE["source"]["settings"]
        text = "id,mail,amount,at,secret\n" + "".join(f"{i},{mail},{amount},2026-12-01T10:00:00Z,secret{i}\n" for i, mail, amount in rows)
        boto3.client("s3", endpoint_url=s["endpoint"], aws_access_key_id=s["access_key_id"], aws_secret_access_key=s["secret_access_key"],
                     region_name="us-east-1").put_object(Bucket=s["bucket"], Key=f"proof/{name}.csv", Body=text.encode())

    def busy(self):
        pass


@pytest.fixture
def origin(monkeypatch):
    kinds = {"kafka": Topic, "files_s3": Files}
    if LIVE["source"]["kind"] not in kinds:
        pytest.skip("needs Kafka or files as source")
    made = kinds[LIVE["source"]["kind"]]()
    monkeypatch.setitem(LIVE["source"], "settings", {**LIVE["source"]["settings"], **made.extra})
    monkeypatch.setattr(live, "Origin", lambda: made)
    return made


def test_a_copy_is_compared_and_repaired(running, origin):  # noqa: F811
    p = Path(running)
    for kind in p.stores:
        run = p.compare(kind)
        assert run["verdict"] == "same" and run["counts"]["source_rows"] == run["counts"]["lake_rows"] == ROWS, (kind, run, running.log()[-3000:])
        for query in SPOIL:
            p.sql(kind, query)
        run = p.compare(kind)
        counts = [run["counts"][k] for k in ("missing", "extra", "different", "not_judged")]
        if origin.keeps:  # nobody can say that such a row is wrong, so it stays, and the result is not green
            assert run["verdict"] == "differs" and counts == [2, 0, 1, 1], (kind, run)
            assert p.compare(kind, repair=True)["verdict"] == "partly", (kind, running.log()[-3000:])
            assert p.compare(kind)["verdict"] == "partly" and p.count(kind) == ROWS + 1
        else:
            assert run["verdict"] == "differs" and counts == [2, 1, 1, 0], (kind, run)
            assert p.compare(kind, repair=True)["verdict"] == "repaired", (kind, running.log()[-3000:])
            assert p.compare(kind)["verdict"] == "same" and p.count(kind) == ROWS
    assert "example.test" not in running.log()


def test_a_topic_that_forgets_is_not_called_the_same(running, origin):  # noqa: F811
    """Kafka removed old messages, and the copy keeps their rows. They are no fault of the copy, and nothing shows that they are right."""
    if LIVE["source"]["kind"] != "kafka":
        pytest.skip("only Kafka")
    make = origin.make
    origin.make = lambda: make("delete")
    p = Path(running)
    for part in range(3):
        origin.rpk("trim-prefix", origin.table, "-p", str(part), "-o", "20", "--no-confirm")
    for kind in p.stores:
        run = p.compare(kind)
        assert run["verdict"] == "partly" and "may have forgotten" in run["reason"] and run["counts"]["not_judged"] == ROWS - run["counts"]["source_rows"] > 0, run
