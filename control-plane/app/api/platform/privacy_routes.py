"""Adds the privacy module's further routes. ``privacy.py`` and ``privacy_internal.py`` hold the first ones."""
from fastapi import FastAPI

from app.api.platform import customer_keys, keys_internal, privacy_actions, privacy_evidence, privacy_intake, privacy_outside


def attach(app: FastAPI) -> None:
    app.include_router(customer_keys.router, prefix="/api/v1/privacy", tags=["Privacy"])
    keys_internal.attach(app)
    app.include_router(privacy_actions.router, prefix="/api/v1/privacy", tags=["Privacy"])
    for module in (privacy_evidence, privacy_intake, privacy_outside):
        app.include_router(module.router, prefix="/api/v1/privacy", tags=["Privacy"])
        app.include_router(module.public, prefix="/api/v1/public", tags=["Privacy, without sign-in"])
