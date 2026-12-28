"""Data residency (#9). Routes: contract/api.md."""
from __future__ import annotations

from typing import Annotated, Any, Dict, List, Literal, Optional
from uuid import UUID

from fastapi import APIRouter, Body, Depends, HTTPException, Query, Response, status
from pydantic import Field, field_validator, model_validator
from sqlalchemy.orm import Session

from app.api.platform.deps import actor, module_enabled
from app.auth.dependencies import CurrentUser, require_permission
from app.database import get_db
from app.models.connection import Connection
from app.schemas.platform import ResidencyRule, Strict
from app.services.platform import (
    access_findings, evidence, policyd, residency_gate, residency_keys, residency_map, residency_places,
    residency_routing,
)

enabled = module_enabled("residency")
router = APIRouter(dependencies=[Depends(enabled)])
can_write = require_permission("platform:write")


class EngineRegion(Strict):
    """``engine`` is an engine type such as "trino", "mcp:<tool server>" or "agent:<subject>"."""

    engine: str = Field(min_length=1, max_length=255, pattern=r"^\S+$")
    region: str = Field(min_length=1, max_length=30, pattern=r"^\S+$")
    # More regions whose tables it may read when queries are routed by region, as in a rule: "eu-*", "country:de".
    serves: List[Annotated[str, Field(min_length=1, max_length=60, pattern=r"^\S+$")]] = Field(default_factory=list, max_length=50)

    @field_validator("engine")
    @classmethod
    def _lower(cls, value: str) -> str:
        if value.lower().startswith("region:"):
            raise ValueError("an engine name cannot start with 'region:'")
        return value.lower()


class RoutingIn(Strict):
    mode: Literal["off", "watch", "enforce"]
    # Tables with masked or summed data that may be read from another region, such as "sums.*".
    shared_tables: List[Annotated[str, Field(min_length=3, max_length=512, pattern=r"^[^.\s]+\.[^.\s]+$")]] = Field(default_factory=list, max_length=500)


class KeyRuleIn(Strict):
    mode: Literal["off", "watch", "enforce"]
    # Regions, "country:in" or "area:eea". Not "not:": a list of what is allowed is easier to check.
    regions: List[str] = Field(default_factory=list, max_length=50)
    installation_region: Optional[str] = Field(None, max_length=60, pattern=r"^\s*\S*\s*$")

    @field_validator("regions")
    @classmethod
    def _readable(cls, value: List[str]) -> List[str]:
        out = list(dict.fromkeys(v.strip().lower() for v in value))
        if any(v.startswith("not:") for v in out):
            raise ValueError("name the regions that are allowed, not those that are not")
        return ResidencyRule(allowed_regions=out).allowed_regions if out else out

    @model_validator(mode="after")
    def _some(self) -> "KeyRuleIn":
        if self.mode != "off" and not self.regions:
            raise ValueError("name at least one region")
        return self


class PlaceIn(Strict):
    place: str = Field(min_length=3, max_length=300)
    region: Optional[str] = Field(None, max_length=60, pattern=r"^\s*\S*\s*$")  # empty: use what was found


def _away(exc: policyd.Unavailable) -> HTTPException:
    return HTTPException(status.HTTP_503_SERVICE_UNAVAILABLE, detail=str(exc))


@router.get("/map")
def get_map(db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> List[Dict[str, Any]]:
    """``unchecked_columns`` is null while the table was never measured: nobody knows how many."""
    try:
        return residency_map.build(db, user.bank_id)
    except policyd.Unavailable as exc:
        raise _away(exc)


@router.get("/engines", response_model=List[EngineRegion])
def get_engines(db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)):
    return residency_map.engines(residency_map.setting(db, user.bank_id))


@router.put("/engines", response_model=List[EngineRegion])
def set_engines(body: List[EngineRegion] = Body(max_length=1000), db: Session = Depends(get_db),
                user: CurrentUser = Depends(can_write)):
    names = [e.engine for e in body]
    if len(set(names)) != len(names):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="An engine is listed twice")
    row = residency_map.setting(db, user.bank_id, lock=True)
    if row is None:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The residency module is switched off")
    engines = [e.model_dump(exclude_defaults=True) for e in sorted(body, key=lambda e: e.engine)]
    row.options = {**(row.options or {}), "engines": engines}
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="residency_engines", subject="residency",
                    body={"engines": engines})
    db.commit()
    return engines


# ── Queries go to the engine in the region of their tables ─────────────────
@router.get("/routing")
def get_routing(db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> Dict[str, Any]:
    """The setting, and the tables that no engine may read, each with the reason."""
    try:
        return residency_routing.shown(db, user.bank_id)
    except policyd.Unavailable as exc:
        raise _away(exc)


@router.put("/routing", status_code=status.HTTP_204_NO_CONTENT)
def set_routing(body: RoutingIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Response:
    """``watch`` sends queries to the right engine and only logs those over two regions; ``enforce`` refuses them."""
    row = residency_map.setting(db, user.bank_id, lock=True)
    if row is None:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The residency module is switched off")
    change = {"region_routing": body.mode, "shared_tables": sorted({t.lower() for t in body.shared_tables})}
    row.options = {**(row.options or {}), **change}
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="residency_routing", subject="residency", body=change)
    db.commit()
    return Response(status_code=status.HTTP_204_NO_CONTENT)


# ── Where encryption keys may be ────────────────────────────────────────────
@router.get("/keys")
def get_keys(db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> Dict[str, Any]:
    """The rule, and every key that protects data of this customer. ``proven`` is false where a person typed the region."""
    row = residency_map.setting(db, user.bank_id)
    try:
        return residency_keys.shown(db, user.bank_id, row.options if row else None)
    except policyd.Unavailable as exc:
        raise _away(exc)


@router.put("/keys")
def set_keys(body: KeyRuleIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    row = residency_map.setting(db, user.bank_id, lock=True)
    if row is None:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="The residency module is switched off")
    change = {"key_mode": body.mode, "key_regions": body.regions, "installation_key_region": (body.installation_region or "").strip().lower() or None}
    row.options = {**(row.options or {}), **change}
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="residency_keys", subject="residency", body=change)
    db.flush()
    try:
        out = residency_keys.shown(db, user.bank_id, row.options)
        residency_keys.report(db, user.bank_id)
    except policyd.Unavailable as exc:
        db.rollback()
        raise _away(exc)
    db.commit()
    return out


# ── Where sources, destinations and embedding servers are ───────────────────
@router.get("/places")
def list_places(db: Session = Depends(get_db), user: CurrentUser = Depends(enabled)) -> List[Dict[str, Any]]:
    return residency_places.listed(db, user.bank_id)


@router.put("/places")
def set_place(body: PlaceIn, db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> List[Dict[str, Any]]:
    if body.place not in {s.place for s in residency_places.spots(db, user.bank_id)}:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="This place is not known")
    residency_places.set_region(db, user.bank_id, body.place, body.region)
    evidence.append(db, bank_id=user.bank_id, actor=actor(user), kind="residency_place", subject=body.place,
                    body={"region": (body.region or "").strip() or None})
    db.commit()
    return residency_places.listed(db, user.bank_id)


@router.post("/places/find")
def find_places(db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> List[Dict[str, Any]]:
    """Look up every region again. Asks DNS, and AWS for the location of S3 buckets."""
    spots = residency_places.spots(db, user.bank_id)
    db.rollback()  # no open transaction while others answer
    residency_places.keep_found(db, user.bank_id, residency_places.look_all(spots))
    db.commit()
    return residency_places.listed(db, user.bank_id)


@router.get("/connections/{connection_id}")
def check_connection(connection_id: UUID, db: Session = Depends(get_db),
                     user: CurrentUser = Depends(enabled)) -> List[Dict[str, Any]]:
    """The tables of a connection that a rule does not allow at its destination."""
    connection = db.query(Connection).filter(
        Connection.connection_id == connection_id, Connection.is_deleted.is_(False),
        Connection.bank_id.is_(None) if user.bank_id is None else Connection.bank_id == user.bank_id).first()
    if connection is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    try:
        return residency_gate.wrong_now(db, user.bank_id, connection)
    except policyd.Unavailable as exc:
        raise _away(exc)


@router.get("/findings")
def list_findings(finding_status: Optional[Literal["open", "resolved"]] = Query(None, alias="status"),
                  limit: int = Query(200, ge=1, le=1000), db: Session = Depends(get_db),
                  user: CurrentUser = Depends(enabled)) -> List[Dict[str, Any]]:
    return access_findings.listed(db, user.bank_id, "residency", finding_status, limit)


@router.post("/findings/refresh")
def refresh_findings(db: Session = Depends(get_db), user: CurrentUser = Depends(can_write)) -> Dict[str, int]:
    try:
        counts = residency_map.refresh_findings(db, user.bank_id)
    except policyd.Unavailable as exc:
        raise _away(exc)
    db.commit()
    return counts


@router.post("/findings/{finding_id}/resolve")
def resolve_finding(finding_id: UUID, db: Session = Depends(get_db),
                    user: CurrentUser = Depends(can_write)) -> Dict[str, Any]:
    row = access_findings.resolve(db, user.bank_id, "residency", finding_id, actor(user))
    if row is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    return access_findings.shown(row)
