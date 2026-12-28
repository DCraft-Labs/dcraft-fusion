"""Is the control plane alive, and can it work?"""
import logging

import redis
from fastapi import APIRouter
from fastapi.responses import JSONResponse
from sqlalchemy import text

from app.config import settings
from app.database import engine

logger = logging.getLogger(__name__)
router = APIRouter()


@router.get("/health")
async def health_check():
    """Basic health check"""
    return {
        "status": "healthy",
        "service": "fusion-cdc-control-plane",
        "version": "0.1.0"
    }


@router.get("/health/ready")
def readiness_check():
    """Kubernetes readiness probe. Without the database nothing works. Without Redis the console still does."""
    checks = {"database": "connected", "redis": "connected"}
    try:
        with engine.connect() as at:
            at.execute(text("SELECT 1"))
    except Exception as e:
        logger.warning("not ready, the database does not answer: %s", type(e).__name__)
        checks["database"] = "not reachable"
    try:
        with redis.from_url(settings.REDIS_URL, socket_connect_timeout=2, socket_timeout=2) as at:
            at.ping()
    except Exception as e:
        logger.warning("Redis does not answer: %s", type(e).__name__)
        checks["redis"] = "not reachable"
    ready = checks["database"] == "connected"
    return JSONResponse({"status": "ready" if ready else "not ready", "checks": checks}, status_code=200 if ready else 503)


@router.get("/health/live")
async def liveness_check():
    """Kubernetes liveness probe"""
    return {"status": "alive"}
