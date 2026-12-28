"""People, their roles and the customers they belong to. For administrators of the installation only.

Everything that needs a second person (approving an erasure, releasing a legal hold) needs this first: a new
installation has one account.
"""
from datetime import datetime, timezone
from typing import Any, Dict, Iterable, List, Optional
from uuid import UUID

from fastapi import APIRouter, Depends, HTTPException, status
from pydantic import BaseModel, ConfigDict, EmailStr, Field, field_validator
from sqlalchemy import func, text
from sqlalchemy.orm import Session, selectinload

from app.auth.dependencies import CurrentUser, get_current_superuser
from app.auth.password import hash_password
from app.auth.sign_in import clear_attempts
from app.database import get_db
from app.models.auth import AuditLog, Customer, RefreshToken, Role, User
from app.models.source_destination import Destination, Source
from app.schemas.auth import strong_password

router = APIRouter(prefix="/people")
_LOCK = 7_301_122_402  # one change of people at a time, so that two administrators cannot remove each other


class Strict(BaseModel):
    model_config = ConfigDict(extra="forbid")


class PasswordIn(Strict):
    password: str = Field(min_length=8, max_length=72)  # bcrypt reads no more
    _strong = field_validator("password")(strong_password)


class PersonIn(PasswordIn):
    username: str = Field(min_length=3, max_length=255, pattern=r"^\S+$")
    email: EmailStr
    first_name: Optional[str] = Field(None, max_length=255)
    last_name: Optional[str] = Field(None, max_length=255)
    is_superuser: bool = False
    bank_id: Optional[UUID] = None
    of_installation: bool = Field(False, description="Belongs to the installation itself, so what has no customer is theirs")
    roles: List[str] = Field(default_factory=list, max_length=50)


class PersonChange(Strict):
    """Only what is sent changes."""
    is_active: Optional[bool] = None
    is_superuser: Optional[bool] = None
    bank_id: Optional[UUID] = None
    of_installation: Optional[bool] = None
    roles: Optional[List[str]] = Field(None, max_length=50)


class CustomerIn(Strict):
    name: str = Field(min_length=1, max_length=255)

    @field_validator("name")
    @classmethod
    def _trimmed(cls, v: str) -> str:
        if not v.strip():
            raise ValueError("The name is empty")
        return v.strip()


def _out(user: User) -> Dict[str, Any]:
    return {"user_id": user.user_id, "username": user.username, "email": user.email, "is_active": user.is_active,
            "name": " ".join(n for n in (user.first_name, user.last_name) if n) or user.full_name,
            "is_superuser": user.is_superuser, "bank_id": user.bank_id, "of_installation": user.of_installation, "last_login_at": user.last_login_at,
            "roles": sorted(r.role_name for r in user.roles if r.is_active)}


def _alone(db: Session, me: CurrentUser) -> None:
    """From here on nobody else changes people, and the caller still is an administrator."""
    db.execute(text("SELECT pg_advisory_xact_lock(:key)"), {"key": _LOCK})
    still = db.query(User.user_id).filter(User.user_id == me.user_id, User.is_active.is_(True), User.is_superuser.is_(True)).first()
    if still is None:
        raise HTTPException(status.HTTP_403_FORBIDDEN, detail="Superuser privileges required")


def _roles(db: Session, names: Iterable[str]) -> List[Role]:
    found = db.query(Role).filter(Role.role_name.in_(set(names)), Role.is_active.is_(True), Role.role_level != "superadmin").all()
    if unknown := set(names) - {r.role_name for r in found}:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=f"There is no such role: {', '.join(sorted(unknown))}")
    return found


def _customer(db: Session, bank_id: Optional[UUID]) -> Optional[UUID]:
    if bank_id is not None and bank_id not in _ids(db):
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="There is no such customer")
    return bank_id


def _one_place(bank_id: Optional[UUID], of_installation: Optional[bool]) -> None:
    if bank_id is not None and of_installation:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail="A person belongs to one customer or to the installation, not to both")


def _ids(db: Session) -> set:
    """Every customer: those with a name, and those that only rows know."""
    return {i for column in (Customer.bank_id, User.bank_id, Source.bank_id, Destination.bank_id)
            for (i,) in db.query(column).filter(column.isnot(None)).distinct()}


def _log(db: Session, me: CurrentUser, action: str, row: Any, **details: Any) -> None:
    db.add(AuditLog(user_id=me.user_id, username=me.username, action=action, status="success", bank_id=row.bank_id,
                    resource_type="customer" if isinstance(row, Customer) else "user",
                    resource_id=row.bank_id if isinstance(row, Customer) else row.user_id, details=details))


def _sign_out(db: Session, user: User) -> None:
    db.query(RefreshToken).filter(RefreshToken.user_id == user.user_id, RefreshToken.is_revoked.is_(False)).update(
        {"is_revoked": True, "revoked_at": datetime.now(timezone.utc)}, synchronize_session=False)


def _person(db: Session, user_id: UUID) -> User:
    user = db.query(User).filter(User.user_id == user_id).populate_existing().first()
    if user is None:
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    return user


def _rights(user: User) -> Dict[str, Any]:
    return {"is_active": user.is_active, "is_superuser": user.is_superuser, "bank_id": user.bank_id and str(user.bank_id),
            "of_installation": user.of_installation, "roles": sorted(r.role_name for r in user.roles)}


@router.get("")
def list_people(db: Session = Depends(get_db), me: CurrentUser = Depends(get_current_superuser)) -> List[Dict[str, Any]]:
    return [_out(u) for u in db.query(User).options(selectinload(User.roles)).order_by(func.lower(User.username))]


@router.post("", status_code=status.HTTP_201_CREATED)
def add_person(body: PersonIn, db: Session = Depends(get_db), me: CurrentUser = Depends(get_current_superuser)) -> Dict[str, Any]:
    _one_place(body.bank_id, body.of_installation)
    _alone(db, me)
    if db.query(User.user_id).filter(func.lower(User.username) == body.username.lower()).first():
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This user name is taken")
    if db.query(User.user_id).filter(func.lower(User.email) == body.email.lower()).first():
        raise HTTPException(status.HTTP_409_CONFLICT, detail="This email address is taken")
    user = User(username=body.username, email=body.email, first_name=body.first_name, last_name=body.last_name,
                password_hash=hash_password(body.password), is_active=True, is_superuser=body.is_superuser,
                bank_id=_customer(db, body.bank_id), of_installation=body.of_installation, roles=_roles(db, body.roles))
    db.add(user)
    db.flush()
    _log(db, me, "user_added", user, **_rights(user))
    db.commit()
    return _out(user)


@router.patch("/{user_id}")
def change_person(user_id: UUID, body: PersonChange, db: Session = Depends(get_db),
                  me: CurrentUser = Depends(get_current_superuser)) -> Dict[str, Any]:
    """Rights count from the next request on, also for somebody who is signed in."""
    _one_place(body.bank_id, body.of_installation)
    _alone(db, me)
    user, asked = _person(db, user_id), body.model_fields_set
    if user.user_id == me.user_id and (body.is_active is False or body.is_superuser is False):
        raise HTTPException(status.HTTP_409_CONFLICT, detail="You cannot take away your own access. Ask another administrator")
    before = _rights(user)
    if body.is_superuser is not None:
        user.is_superuser = body.is_superuser
    if "bank_id" in asked and body.bank_id != user.bank_id:
        user.bank_id, user.sub_tenant_id = _customer(db, body.bank_id), None
    if body.of_installation is not None:
        user.of_installation = body.of_installation
    if user.of_installation and user.bank_id is not None:  # the one that was sent counts
        if body.of_installation:
            user.bank_id = user.sub_tenant_id = None
        else:
            user.of_installation = False
    if body.roles is not None:
        kept = [r for r in user.roles if r.role_level == "superadmin" and user.is_superuser]
        user.roles = kept + _roles(db, set(body.roles) - {r.role_name for r in kept})
    if body.is_active is not None:
        user.is_active = body.is_active
        if not body.is_active:
            _sign_out(db, user)
    if _rights(user) != before:
        _log(db, me, "user_rights_changed", user, before=before, after=_rights(user))
    db.commit()
    return _out(user)


@router.post("/{user_id}/password", status_code=status.HTTP_204_NO_CONTENT)
def new_password(user_id: UUID, body: PasswordIn, db: Session = Depends(get_db), me: CurrentUser = Depends(get_current_superuser)) -> None:
    """For somebody who forgot theirs. Signs them out everywhere and opens a locked account."""
    _alone(db, me)
    user = _person(db, user_id)
    if user.user_id == me.user_id:
        raise HTTPException(status.HTTP_409_CONFLICT, detail="Change your own password in your settings: that asks for the present one")
    user.password_hash, user.password_changed_at = hash_password(body.password), datetime.now(timezone.utc)
    clear_attempts(user)
    _sign_out(db, user)
    _log(db, me, "user_password_reset", user)
    db.commit()


@router.get("/roles")
def list_roles(db: Session = Depends(get_db), me: CurrentUser = Depends(get_current_superuser)) -> List[Dict[str, Any]]:
    rows = db.query(Role).options(selectinload(Role.permissions)).filter(Role.is_active.is_(True), Role.role_level != "superadmin")
    return [{"name": r.role_name, "label": r.display_name, "description": r.description,
             "permissions": sorted(p.permission_name for p in r.permissions if p.is_active)} for r in rows.order_by(Role.display_name)]


@router.get("/customers")
def list_customers(db: Session = Depends(get_db), me: CurrentUser = Depends(get_current_superuser)) -> List[Dict[str, Any]]:
    names = {c.bank_id: c.name for c in db.query(Customer)}
    count = dict(db.query(User.bank_id, func.count()).filter(User.bank_id.isnot(None)).group_by(User.bank_id).all())
    out = [{"bank_id": i, "name": names.get(i), "people": count.get(i, 0)} for i in _ids(db)]
    return sorted(out, key=lambda c: (c["name"] is None, (c["name"] or str(c["bank_id"])).lower()))


@router.post("/customers", status_code=status.HTTP_201_CREATED)
def add_customer(body: CustomerIn, db: Session = Depends(get_db), me: CurrentUser = Depends(get_current_superuser)) -> Dict[str, Any]:
    _alone(db, me)
    _name_free(db, body.name)
    row = Customer(name=body.name)
    db.add(row)
    db.flush()
    _log(db, me, "customer_added", row, name=row.name)
    db.commit()
    return {"bank_id": row.bank_id, "name": row.name, "people": 0}


@router.put("/customers/{bank_id}")
def name_customer(bank_id: UUID, body: CustomerIn, db: Session = Depends(get_db),
                  me: CurrentUser = Depends(get_current_superuser)) -> Dict[str, Any]:
    """Another name, or the first one for a customer that only had an ID."""
    _alone(db, me)
    if bank_id not in _ids(db):
        raise HTTPException(status.HTTP_404_NOT_FOUND, detail="Not found")
    _name_free(db, body.name, bank_id)
    row = db.get(Customer, bank_id) or Customer(bank_id=bank_id)
    before, row.name = row.name, body.name
    db.add(row)
    _log(db, me, "customer_named", row, before=before, name=row.name)
    db.commit()
    return {"bank_id": row.bank_id, "name": row.name, "people": db.query(User).filter(User.bank_id == bank_id).count()}


def _name_free(db: Session, name: str, except_id: Optional[UUID] = None) -> None:
    if db.query(Customer.bank_id).filter(func.lower(Customer.name) == name.lower(), Customer.bank_id != (except_id or UUID(int=0))).first():
        raise HTTPException(status.HTTP_409_CONFLICT, detail="Another customer has this name")
