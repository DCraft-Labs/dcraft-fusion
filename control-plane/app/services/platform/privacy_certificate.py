"""The erasure certificate: what was removed, how it was checked, and what was not checked."""
from __future__ import annotations

import json
from typing import Any, Dict, List, Optional

from sqlalchemy.orm import Session

from app.models.platform import ErasureRequest, Evidence
from app.services.platform import evidence, privacy_known, privacy_places, privacy_sealed
from app.services.platform.privacy_copies import remains
from app.services.platform.privacy_erasure import left_out
from app.services.platform.privacy_steps import JOBS
from app.services.platform.privacy_models import RequestFacts
from app.services.platform.privacy_tables import LAKE

NOT_CHECKED = [
    "Source databases, topics and other systems that are not listed under places. The person may still be there.",
    "Logs, replicas, backups and old versions that the systems under places keep of what was deleted there.",
    "Backups of the lake and of the other destinations, copies of them that others made, and object versions or replicas kept by the storage service.",
    "Redis: messages that were waiting, and messages already read but not yet confirmed. Deleted messages can stay "
    "in the server's memory, dump files and replicas for a while.",
    "Redis: hashes of row keys in fusion:sink:touched and fusion:sink:newer. They hold no values, but where a row key "
    "is itself personal, such as a phone number, its hash could be guessed.",
    "Messages set aside in Redis (dead letters) for tables that are not in this erasure.",
    "Messages set aside in Redis after this request closed that could not be searched. The lake writer marks them "
    "unchecked=1. Delete them once their cause is fixed.",
    "Values that did not fit their column. The lake writer keeps them in the column _cdc_misfits; if the person "
    "key itself did not fit, the row was not recognised.",
    "Other tables or catalogs that use the same files, and queries that were running.",
    "Older commits of a Nessie server. They still name the deleted files, which can no longer be read there. "
    "Its other branches and tags were only checked for tables with the same name, id or folder, not read.",
    "Files outside each table's own folder, exports, caches and copies made by query engines or people.",
    "Logs and temporary files of the source, the capture workers and the query engines.",
    "Other values that identify the same person. Only the exact value given was looked for, ignoring "
    "upper and lower case and spaces around it, and only in each table's person key column.",
    "Free text, nested fields and other columns that may mention the person in rows that belong to someone else.",
    "Names of people who use this product: in its evidence ledger, its counts of queries and its accounts.",
    "The same data under a name we do not connect with it: another table or view of the source, or the same database set up "
    "again under another address. Whoever loads that later brings the person back.",
    "Row keys of removed rows, which can stay in delete files until the table is next compacted.",
]


def _ledger(db: Session, req: ErasureRequest, job_ids: List[str], table_refs: List[str]) -> List[Dict[str, Any]]:
    chain = evidence.chain_of(req.bank_id)
    rows = (db.query(Evidence).filter(
        Evidence.chain_id == chain, Evidence.kind.in_(["erasure", *(f"job.{k}" for k in JOBS)]),
        Evidence.subject.in_([str(req.erasure_request_id), *table_refs])).order_by(Evidence.seq))
    wanted = set(job_ids)
    out = []
    for row in rows:
        body = json.loads(row.body)
        if row.kind == "erasure" or body.get("job_id") in wanted:
            out.append({"seq": row.seq, "at": row.at, "actor": row.actor, "kind": row.kind,
                        "subject": row.subject, "body": body, "hash": row.hash})
    return out


def _copy_limits(entry: Dict[str, Any], check: Dict[str, Any]) -> List[str]:
    name = f"{entry['table_ref']} in {entry['engine']}"
    if check.get("never_loaded"):
        return [f"{name}: no row was ever sent there, so nothing was read."]
    out = [f"{name}: {text}" for text in remains(entry["engine"])]
    if entry["rows"] == 0:
        out.append(f"{name}: no row with this value was found. Check that the person key holds the same kind of value.")
    return out


def build(db: Session, req: ErasureRequest) -> Dict[str, Any]:
    plan = req.plan or {}
    entries = list(plan.get("tables", {}).values())
    tables, limits = [], []
    for entry in entries:
        check: Optional[Dict[str, Any]] = entry.get("check")
        tables.append({
            "table_ref": entry["table_ref"], "destination_id": entry["destination_id"],
            "stored_in": entry.get("engine", LAKE), "person_key": entry["person_key"], "rows_removed": entry["rows"],
            "erased_at": entry.get("erased_at"), "verified_at": entry.get("verified_at"), "check": check,
        })
        if entry.get("engine", LAKE) != LAKE:
            limits += _copy_limits(entry, check or {})
            continue
        if check and check.get("table_missing"):
            limits.append(f"{entry['table_ref']}: the catalog has no such table, so nothing was read. Files of a "
                          "table that was dropped may still exist.")
            continue
        if check and not check.get("folder_listed"):
            limits.append(f"{entry['table_ref']}: the table's folder could not be listed completely, so "
                          "files that no snapshot uses may have been missed.")
        if check and check.get("folder_unreadable"):
            limits.append(f"{entry['table_ref']}: {check['folder_unreadable']} files that no snapshot uses "
                          "could not be read, so they were not checked.")
        if entry["rows"] == 0:
            limits.append(f"{entry['table_ref']}: no current row with this value was found. Old versions "
                          "that held it were still removed. Check that this table's person key holds the same kind of value.")
    letters = plan.get("letters") or {}
    for name in letters.get("reload", []):
        limits.append(f"{name}: messages set aside in Redis held this value, but they could not be read or the column "
                      "was not known. They were removed, which may have lost other people's changes, so this table "
                      "should be loaded again.")
    if "after" not in plan.get("swept", []):
        limits.append("Messages the lake writer set aside in Redis (dead letters) have not been checked to the end.")
    job_ids = [j for e in entries for j in e.get("jobs", [])]
    facts = db.get(RequestFacts, req.erasure_request_id)
    return {
        "erasure_request_id": str(req.erasure_request_id),
        "status": req.status,
        "statement": "A record of technical steps and checks. It is not legal advice and does not say that any "
                     "law has been met.",
        "requested_at": req.created_at, "requested_by": str(req.requested_by),
        "law": facts.law if facts else None, "deadline": req.deadline, "reference": facts.external_ref if facts else None,
        "approved_at": req.approved_at, "approved_by": str(req.approved_by), "closed_at": req.closed_at,
        "tables": tables,
        "dead_letters": letters,
        "directories": {
            "people_removed": plan.get("directory_people", 0),
            "statement": "The list of people and groups that this product keeps from Okta and Microsoft Entra for access rules. "
                         "A person is found there by the mail address or the directory's own id, and stays out of it. "
                         "Okta and Entra themselves were not changed."},
        "search": {
            "entries_removed": plan.get("search_log", 0),
            "statement": "Questions that were asked of the search, and questions kept for its quality check, were removed where their "
                         "text or the name of who asked holds the value. Questions that describe the person in other words were not found."},
        "how_it_was_checked": [
            "Outside the lake: after the rows were deleted, every value left in the person key column was read and compared. "
            "Where a destination cannot list them, the erasure was run again and had to find nothing. Each table's check says which.",
            "In the lake: every data file and delete file reachable from any snapshot, branch or tag the catalog lists was "
            "opened, and its person key column was read. Rows hidden by delete files were read too.",
            "Files in the table's folder that no snapshot uses were read as well, where the storage can list them.",
            "Column ranges that manifests keep for removed files were compared with the person.",
            "Messages the lake writer had set aside in Redis were read before the erasure and again after it. In a table "
            "with a known person field only that field was compared.",
        ],
        "time_travel": "Snapshots that still held the person were removed. Older versions of the tables in the lake can "
                       "no longer be queried, including versions known only to the catalog. The snapshot ids are in "
                       "the ledger entries.",
        "keys": privacy_sealed.for_certificate(plan),
        "kept_out": {"since": plan.get("suppressed_at"), "by": "a keyed hash that every writer checks before each write"},
        "not_covered": plan.get("not_covered", []),
        "said_to_be_gone": {
            "statement": "This product once loaded these copies and did not look for the person there, because someone said that they do not exist any more.",
            "copies": privacy_known.said_gone(db, req.bank_id)},
        "left_out": [{"table_ref": x["table_ref"], "why": "A legal hold forbids to erase from this table", "legal_holds": x["holds"],
                      "decided_by": x["by"], "decided_at": x["at"],
                      "rows_removed_before_the_hold": plan.get("begun_and_left_out", {}).get(x["table_ref"], 0)} for x in left_out(db, req).values()],
        "places": {
            "statement": "Every system outside this product that the customer has listed. \"erased\" and \"nothing was there\" say in how_we_know whether this product "
                         "checked it or somebody said so.",
            "places": privacy_places.every_place(db, req.erasure_request_id, plan.get("keys"))},
        "places_we_cannot_reach": {
            "statement": "This product did not erase or check anything in these places. The people responsible for them say what was done.",
            "places": privacy_places.for_certificate(db, req.erasure_request_id)},
        "not_checked": NOT_CHECKED + limits,
        "ledger": _ledger(db, req, job_ids, [e["table_ref"] for e in entries]),
    }


