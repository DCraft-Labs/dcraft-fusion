"""SSH servers in front of a source: whether one can be used, and the key it shows."""
from __future__ import annotations

from fastapi import APIRouter, Depends, HTTPException, Query, status
from pydantic import BaseModel, Field

from app.auth.dependencies import CurrentUser, get_current_user
from app.auth.outside_calls import one_of_few
from app.services.platform import capture_tunnel
from app.utils import ssh_tunnel

router = APIRouter()


class SshServerIn(BaseModel):
    host: str = Field(min_length=1, max_length=255, pattern=r"^\s*[A-Za-z0-9._:\-]+\s*$")
    port: int = Field(22, ge=1, le=65535)


class HostKeyOut(BaseModel):
    host_key: str  # what is stored once a person confirmed it
    fingerprint: str


class TunnelOut(BaseModel):
    possible: bool
    reason: str = ""


@router.get("/ssh-tunnel", response_model=TunnelOut, summary="Whether sources of a type can be behind an SSH server")
def tunnel_possible(connector_type: str = Query(max_length=100), _user: CurrentUser = Depends(get_current_user)) -> TunnelOut:
    reason = capture_tunnel.why_no_tunnel(connector_type)
    return TunnelOut(possible=reason is None, reason=reason or "")


@router.post("/ssh-host-key", response_model=HostKeyOut, summary="The key an SSH server shows now, for a person to compare",
             dependencies=[Depends(one_of_few)])
def read_host_key(payload: SshServerIn, user: CurrentUser = Depends(get_current_user)) -> HostKeyOut:
    if not user.is_superuser and not {"sources:create", "sources:update"} & set(user.permissions):
        raise HTTPException(status.HTTP_403_FORBIDDEN, detail="Not allowed")
    try:
        found = ssh_tunnel.read_host_key(payload.host.strip(), payload.port)
    except ssh_tunnel.TunnelFailed as exc:
        raise HTTPException(status.HTTP_422_UNPROCESSABLE_ENTITY, detail=str(exc)) from exc
    return HostKeyOut(host_key=found.line, fingerprint=found.fingerprint)
