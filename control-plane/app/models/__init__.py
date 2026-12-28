"""
SQLAlchemy ORM Models for Fusion CDC Platform
Complete model definitions for all 42 database tables
"""

# Base classes and mixins
from app.models.base import (
    TimestampMixin,
    SoftDeleteMixin,
    MultiTenancyMixin,
    BaseModel,
)

# Connector models
from app.models.connector import (
    ConnectorDefinition,
    ConnectorVersion,
)

# Source and Destination models
from app.models.source_destination import (
    Source,
    Destination,
)

# Connection models
from app.models.connection import (
    Connection,
    Stream,
    SyncModeConfig,
)

# Monitoring models
from app.models.monitoring import (
    CheckpointState,
    CDCPositionHistory,
    CDCLagMetrics,
    WorkerHeartbeat,
    RedisStreamTracking,
    ConnectionRun,
    ConnectionHealthCheck,
    ConnectionAlertWebhook,
)

# Schema Evolution models
from app.models.schema_evolution import (
    SchemaChangeEvent,
    JSONSchemaCache,
    JSONSchemaEvolution,
    JSONFlattenRule,
)

# System models
from app.models.system import (
    FeatureFlag,
    Alert,
    MaintenanceWindow,
    EventDeadLetterQueue,
    EventDLQRetryHistory,
    ResourceUsage,
    ResourceQuotaViolation,
    TenantDailyUsage,
)

# Authentication models
from app.models.auth import (
    User,
    Role,
    Permission,
    RefreshToken,
    AuditLog,
)

# Resource admission-control models
from app.models.resource_config import (
    ResourceConfig,
)

# Platform modules: upkeep, privacy, cost, access, residency
from app.models import capture  # noqa: F401  (registers the table)
from app.models import capture_choices  # noqa: F401  (registers the tables)
from app.models import capture_outbox  # noqa: F401
from app.models import directory  # noqa: F401  (registers the tables)
from app.models import platform  # noqa: F401  (registers the tables)
from app.models import table_watch  # noqa: F401
from app.models import search  # noqa: F401  (registers the tables)

__all__ = [
    "platform",
    # Base
    "TimestampMixin",
    "SoftDeleteMixin",
    "MultiTenancyMixin",
    "BaseModel",
    # Connectors
    "ConnectorDefinition",
    "ConnectorVersion",
    # Sources & Destinations
    "Source",
    "Destination",
    # Connections
    "Connection",
    "Stream",
    "SyncModeConfig",
    # Monitoring
    "CheckpointState",
    "CDCPositionHistory",
    "CDCLagMetrics",
    "WorkerHeartbeat",
    "RedisStreamTracking",
    "ConnectionRun",
    "ConnectionHealthCheck",
    "ConnectionAlertWebhook",
    # Schema Evolution
    "SchemaChangeEvent",
    "JSONSchemaCache",
    "JSONSchemaEvolution",
    "JSONFlattenRule",
    # System
    "FeatureFlag",
    "Alert",
    "MaintenanceWindow",
    "EventDeadLetterQueue",
    "EventDLQRetryHistory",
    "ResourceUsage",
    "ResourceQuotaViolation",
    "TenantDailyUsage",
    # Authentication
    "User",
    "Role",
    "Permission",
    "RefreshToken",
    "AuditLog",
    # Resource admission-control
    "ResourceConfig",
]
