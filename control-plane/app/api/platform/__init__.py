"""Platform API: shared routes plus one router per module.

Each module owns one file here and one prefix, so modules can be built side by side
without editing ``main.py`` or each other's files.
"""
from fastapi import FastAPI

from app.api.platform import (
    access, access_log, access_tokens, access_tools, capture, capture_holds, capture_internal, capture_loads, capture_modes, capture_outbox,
    capture_sources, capture_ssh, capture_tables, connect, connect_preview, connect_writers, core, cost, cost_bills, cost_more, cost_watch,
    directories, internal, lake_internal, privacy, privacy_internal, privacy_routes, proofs, residency, residency_assessments, residency_register,
    search, search_held, search_stores, upkeep, usage,
)
from app.api.platform import contracts, lineage, transform_checks
from app.services.platform import access_schedule, cost_guard, cost_imports, cost_transfers, lineage_schedule, reports, search_schedule
from app.services.platform import directories as directory_work
from app.services.platform import usage as usage_count


def register(app: FastAPI) -> None:
    app.include_router(core.router, prefix="/api/v1/platform", tags=["Platform"])
    app.include_router(internal.router, prefix="/api/v1/internal/platform", tags=["Platform internal"])
    app.include_router(lake_internal.router, prefix="/api/v1/internal/lake", tags=["Lake internal"])
    app.include_router(access.internal, prefix="/api/v1/internal/access", tags=["AI access internal"])
    app.include_router(capture.router, prefix="/api/v1/capture", tags=["Capture"])
    app.include_router(capture_tables.router, prefix="/api/v1/capture", tags=["Capture"])
    app.include_router(capture_outbox.router, prefix="/api/v1/capture", tags=["Capture"])
    app.include_router(capture_modes.router, prefix="/api/v1/capture", tags=["Capture"])
    app.include_router(capture_holds.router, prefix="/api/v1/capture", tags=["Capture"])
    app.include_router(capture_sources.router, prefix="/api/v1/capture", tags=["Capture"])
    app.include_router(capture_ssh.router, prefix="/api/v1/capture", tags=["Capture"])
    app.include_router(capture_internal.internal, prefix="/api/v1/internal", tags=["Capture internal"])
    app.include_router(capture_outbox.internal, prefix="/api/v1/internal", tags=["Capture internal"])
    app.include_router(capture_loads.internal, prefix="/api/v1/internal", tags=["Capture internal"])
    app.include_router(connect.router, prefix="/api/v1/connect", tags=["Connect"])
    app.include_router(connect.internal, prefix="/api/v1/internal/connect", tags=["Connect internal"])
    app.include_router(directories.router, prefix="/api/v1/connect", tags=["Connect"])
    app.include_router(directories.internal, prefix="/api/v1/internal/directories", tags=["Connect internal"])
    directory_work.attach(app)
    app.include_router(connect_writers.router, prefix="/api/v1/connect", tags=["Connect"])
    app.include_router(connect_preview.router, prefix="/api/v1/connect", tags=["Connect"])
    app.include_router(connect_writers.internal, prefix="/api/v1/internal/connect", tags=["Connect internal"])
    app.include_router(upkeep.router, prefix="/api/v1/upkeep", tags=["Upkeep"])
    app.include_router(privacy.router, prefix="/api/v1/privacy", tags=["Privacy"])
    app.include_router(privacy_internal.router, prefix="/api/v1/internal/privacy", tags=["Privacy internal"])
    privacy_routes.attach(app)
    proofs.attach(app)
    app.include_router(cost.router, prefix="/api/v1/cost", tags=["Cost"])
    app.include_router(cost.internal_router, prefix="/api/v1/internal/cost", tags=["Cost internal"])
    app.include_router(cost_watch.router, prefix="/api/v1/cost", tags=["Cost"])
    app.include_router(cost_more.router, prefix="/api/v1/cost", tags=["Cost"])
    app.include_router(cost_more.internal_router, prefix="/api/v1/internal/cost", tags=["Cost internal"])
    app.include_router(cost_bills.router, prefix="/api/v1/cost", tags=["Cost"])
    cost_transfers.attach(app)
    app.include_router(usage.router, prefix="/api/v1/usage", tags=["Usage"])
    usage_count.attach(app)
    cost_imports.attach(app)
    cost_guard.attach(app)
    app.include_router(access.router, prefix="/api/v1/access", tags=["AI access"])
    app.include_router(access_log.router, prefix="/api/v1/access", tags=["AI access"])
    app.include_router(access_log.internal, prefix="/api/v1/internal/access", tags=["AI access internal"])
    app.include_router(access_tokens.router, prefix="/api/v1/access", tags=["AI access"])
    app.include_router(access_tokens.internal, prefix="/api/v1/internal/access", tags=["AI access internal"])
    app.include_router(access_tools.router, prefix="/api/v1/access", tags=["AI access"])
    app.include_router(access_tools.internal, prefix="/api/v1/internal/access", tags=["AI access internal"])
    app.include_router(residency.router, prefix="/api/v1/residency", tags=["Residency"])
    app.include_router(residency_register.router, prefix="/api/v1/residency", tags=["Residency"])
    app.include_router(residency_assessments.router, prefix="/api/v1/residency", tags=["Residency"])
    reports.attach(app)
    access_schedule.attach(app)
    app.include_router(search.router, prefix="/api/v1/search", tags=["AI search"])
    app.include_router(search_stores.router, prefix="/api/v1/search", tags=["AI search"])
    app.include_router(search_held.router, prefix="/api/v1/search/held", tags=["AI search"])
    app.include_router(search.internal, prefix="/api/v1/internal/search", tags=["AI search internal"])
    search_schedule.attach(app)
    app.include_router(lineage.router, prefix="/api/v1/lineage", tags=["Lineage"])
    app.include_router(contracts.router, prefix="/api/v1/contracts", tags=["Data contracts"])
    app.include_router(transform_checks.router, prefix="/api/v1/contracts/transform-checks", tags=["Data contracts"])
    app.include_router(contracts.internal, prefix="/api/v1/internal/contracts", tags=["Data contracts internal"])
    lineage_schedule.attach(app)
