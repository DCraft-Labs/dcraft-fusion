"""Where sources, destinations and the servers they send texts and files to are: what a person typed and what we found."""
from __future__ import annotations

from concurrent.futures import ThreadPoolExecutor, wait
from datetime import datetime, timedelta, timezone
from typing import Any, Dict, List, NamedTuple, Optional, Tuple
from uuid import UUID

from sqlalchemy.dialects.postgresql import insert as pg_insert
from sqlalchemy.orm import Session, joinedload

from app.connectors import file_services
from app.models.governance import DataPlace
from app.models.source_destination import Destination, Source
from app.services.platform import connect_settings, policyd, residency_regions
from app.services.platform.access_tables import mine


LOOK_SECONDS = 8.0  # for all places together


class Spot(NamedTuple):
    place: str  # destination:<id> | source:<id> | host:<name>
    label: str  # for people
    kind: str
    config: Dict[str, Any]


def _config(row) -> Dict[str, Any]:
    raw = row.config if isinstance(row, Source) else row.connection_config
    raw = raw if isinstance(raw, dict) else {}
    settings = connect_settings.of(raw) or raw
    host = getattr(row, "host", None)
    return {**({"host": host} if host else {}), **settings}


def spot_of(row) -> Spot:
    kind = row.connector_definition.connector_type if row.connector_definition else ""
    if isinstance(row, Source):
        return Spot(f"source:{row.source_id}", f'the source "{row.source_name}"', kind, _config(row))
    return Spot(f"destination:{row.destination_id}", f'the destination "{row.destination_name}"', kind, _config(row))


def embeddings_of(destination: Destination) -> List[Spot]:
    """The servers that get the text of every document: the one in use, and the next one while the model changes."""
    config = _config(destination)
    changing = str(config.get("change_model")).strip().lower() in ("true", "1", "yes", "on")
    addresses = [config.get("embed_url"), config.get("next_embed_url") if changing else None]
    hosts = dict.fromkeys(h for h in map(residency_regions.host_of, addresses) if h)
    return [Spot(f"host:{h}", f"the embedding server {h}", "host", {"host": h}) for h in hosts]


def services_of(source: Source) -> List[Spot]:
    """The servers that get scanned pages, pictures and recordings of a source."""
    out: Dict[str, Spot] = {}
    for what, address in file_services.addresses(_config(source)).items():
        host = residency_regions.host_of(address)
        if host:
            out.setdefault(host, Spot(f"host:{host}", f"the service for {what} {host}", "host", {"host": host}))
    return list(out.values())


def spots(db: Session, bank_id: Optional[UUID]) -> List[Spot]:
    out: Dict[str, Spot] = {}
    for model in (Source, Destination):
        rows = (mine(db.query(model).options(joinedload(model.connector_definition)), model, bank_id)
                .filter(model.is_deleted.is_(False)))
        for row in rows:
            for spot in [spot_of(row), *(embeddings_of(row) if model is Destination else services_of(row))]:
                out.setdefault(spot.place, spot)
    return sorted(out.values(), key=lambda s: (s.place.split(":")[0], s.label))


def saved(db: Session, bank_id: Optional[UUID]) -> Dict[str, DataPlace]:
    return {row.place: row for row in mine(db.query(DataPlace), DataPlace, bank_id)}


def _keep(db: Session, bank_id: Optional[UUID], place: str, **values: Any) -> None:
    row = mine(db.query(DataPlace), DataPlace, bank_id).filter(DataPlace.place == place).with_for_update().first()
    if row is None:
        db.execute(pg_insert(DataPlace).values(bank_id=bank_id, place=place).on_conflict_do_nothing())
        row = mine(db.query(DataPlace), DataPlace, bank_id).filter(DataPlace.place == place).with_for_update().one()
    for key, value in values.items():
        setattr(row, key, value)
    db.flush()


def set_region(db: Session, bank_id: Optional[UUID], place: str, region: Optional[str]) -> None:
    _keep(db, bank_id, place, region=(region or "").strip() or None)


def _find(spot: Spot, online: bool) -> Optional[residency_regions.Found]:
    if spot.kind == "host":
        return residency_regions.find_host(spot.config["host"], online)
    return residency_regions.find(spot.kind, spot.config, online)


def look_all(spots_: List[Spot]) -> List[Tuple[Spot, Optional[residency_regions.Found]]]:
    """Asks other systems, so call it without an open transaction.

    A place that gets no answer in time is left out, so what was known of it stays and it is asked again."""
    pool = ThreadPoolExecutor(max_workers=8)  # not "with": that waits for names nobody answers for, which has no time limit
    try:
        jobs = [pool.submit(_find, s, True) for s in spots_]
        answered = wait(jobs, LOOK_SECONDS).done
        out = [(s, j.result() if j in answered else _find(s, False), j in answered) for s, j in zip(spots_, jobs)]
        return [(s, found) for s, found, sure in out if found or sure]
    finally:
        pool.shutdown(wait=False, cancel_futures=True)


def keep_found(db: Session, bank_id: Optional[UUID], results: List[Tuple[Spot, Optional[residency_regions.Found]]]) -> None:
    for spot, found in results:
        _keep(db, bank_id, spot.place, found_region=found.region[:60] if found else None,
              found_from=found.how if found else None, found_at=datetime.now(timezone.utc))


def look_due(db: Session, bank_id: Optional[UUID]) -> None:
    """Once a day for every place, and at once for new ones. Commits."""
    known, old = saved(db, bank_id), datetime.now(timezone.utc) - timedelta(days=1)
    due = [s for s in spots(db, bank_id)
           if s.place not in known or known[s.place].found_at is None or known[s.place].found_at < old]
    db.rollback()
    if due:
        keep_found(db, bank_id, look_all(due))
        db.commit()


def look(db: Session, bank_id: Optional[UUID], spot: Spot, online: bool = True) -> Optional[residency_regions.Found]:
    """Look for the region now and remember the answer. An address that changed loses the old one."""
    got = look_all([spot]) if online else [(spot, _find(spot, False))]
    found = got[0][1] if got else None
    keep_found(db, bank_id, [(spot, found)])
    return found


def regions(row: Optional[DataPlace]) -> List[str]:
    """What a rule has to allow. Two names when the typed and the found region differ."""
    return residency_regions.both(row.region, row.found_region) if row else []


def listed(db: Session, bank_id: Optional[UUID]) -> List[Dict[str, Any]]:
    known = saved(db, bank_id)
    out = []
    for spot in spots(db, bank_id):
        row = known.get(spot.place)
        out.append({"place": spot.place, "label": spot.label, "type": spot.kind,
                    "region": row.region if row else None, "found_region": row.found_region if row else None,
                    "found_from": row.found_from if row else None, "found_at": row.found_at if row else None,
                    "differs": bool(row and residency_regions.differ(row.region, row.found_region))})
    names = [r for o in out for r in (o["region"], o["found_region"]) if r]
    try:
        country = policyd.countries(names) if names else {}
    except policyd.Unavailable:
        country = {}
    for o in out:
        typed, found = country.get(o["region"] or ""), country.get(o["found_region"] or "")
        o["country"] = found or typed or None
        # "de" and "eu-central-1" say the same.
        if o["differs"] and typed and typed == found and o["region"].strip().lower() == typed:
            o["differs"] = False
    return out
