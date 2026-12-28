"""Whose rows a signed-in person may open. This is the only place that decides it.

A row belongs to a customer (``bank_id``) and, inside it, to a part (``sub_tenant_id``). Administrators
of a customer have no part, so the parts alone say nothing: both columns are always compared. An
account without a customer, as /register makes them, reaches nothing at all, not even rows that also
have none: those belong to the superusers, and to people whom one of them assigned to the installation
itself (``of_installation``), for a company that is its own only customer. Their roles still decide what
they may do.
"""
from __future__ import annotations

from typing import Any, Optional
from uuid import UUID

from sqlalchemy import and_, false, true

NO_CUSTOMER = ("Your account does not belong to a customer yet, so there is nothing it may see or change. "
               "Ask an administrator to assign it to one.")


def has_customer(user: Any) -> bool:
    """False for an account that nobody assigned yet. A superuser needs no customer."""
    return bool(getattr(user, "is_superuser", False) or getattr(user, "of_installation", False)) or user.bank_id is not None


def of_customer(model, user: Any):
    """Rows of the person's customer, whatever the part. For somebody of the installation: the rows that have none."""
    return model.bank_id == user.bank_id if has_customer(user) else false()


def of_part(model, user: Any):
    """Rows of the person's own customer and part, also for a superuser."""
    return and_(of_customer(model, user), model.sub_tenant_id == user.sub_tenant_id)


def in_reach(model, user: Any):
    """Rows the person may open: a superuser every one, everybody else those of their customer and part."""
    return true() if getattr(user, "is_superuser", False) else of_part(model, user)


def may_open(row: Any, user: Any) -> bool:
    """The same as ``in_reach``, for a row that was read already."""
    if getattr(user, "is_superuser", False):
        return True
    return has_customer(user) and (row.bank_id, row.sub_tenant_id) == (user.bank_id, user.sub_tenant_id)


def beside(model, bank_id: Optional[UUID], sub_tenant_id: Optional[UUID]):
    """Rows with the same owner, for names that may be used once. Never to decide what somebody may open."""
    return and_(model.bank_id == bank_id, model.sub_tenant_id == sub_tenant_id)
