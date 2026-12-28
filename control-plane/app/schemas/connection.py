"""Pydantic schemas for Connection and Stream configuration"""

from datetime import datetime
from typing import Any, Dict, List, Literal, Optional
from uuid import UUID

from pydantic import BaseModel, Field, field_validator, model_validator, ConfigDict


# ===========================
# Stream Schemas
# ===========================

class StreamBase(BaseModel):
    """Base schema for stream configuration"""
    
    stream_name: str = Field(..., min_length=1, max_length=255, description="Stream identifier")
    stream_namespace: Optional[str] = Field(None, max_length=255, description="Stream namespace")
    
    # Source Configuration
    source_table_name: str = Field(..., max_length=255, description="Source table/collection name")
    source_schema_name: Optional[str] = Field(None, max_length=255, description="Source schema name")
    
    # Destination Mapping
    destination_table_name: str = Field(..., max_length=255, description="Destination table name")
    destination_schema_name: Optional[str] = Field(None, max_length=255, description="Destination schema")
    
    primary_keys: List[str] = Field(default_factory=list, description="Primary key columns")
    cursor_field: Optional[str] = Field(None, max_length=255, description="Column that grows with every change, for sources that need one")
    
    # Schema and Mapping
    source_schema: Optional[Dict[str, Any]] = Field(None, description="Source table schema")
    destination_schema: Optional[Dict[str, Any]] = Field(None, description="Destination table schema")
    selected_columns: Optional[List[str]] = Field(None, description="Columns to sync (null = all)")
    column_mapping: Dict[str, str] = Field(default_factory=dict, description="Column name mappings")
    
    # Status
    is_enabled: bool = Field(True, description="Enable/disable this stream")
    
    # Per-column transform pipeline steps (assembled from the UI column-level config).
    # Structure: {"transforms": [{"id", "type", "column", ...}, ...]}
    # Saved into Stream.transform_overrides on the server.
    transform_steps: Optional[Dict[str, Any]] = Field(
        None,
        description="Transform pipeline spec for this stream (per-column steps from the UI)"
    )
    
class StreamCreate(StreamBase):
    """Schema for creating a new stream"""
    pass


class StreamUpdate(BaseModel):
    """Schema for updating a stream.

    ``source_table_name`` / ``source_schema_name`` are create-only
    (immutable). To re-point a stream at a different source table, delete
    and recreate it. Unknown keys are rejected with HTTP 422
    (``extra="forbid"``) so silently-dropped fields cannot mask operator
    intent (v1.3.6 Bug #11).
    """
    model_config = ConfigDict(extra="forbid")

    stream_name: Optional[str] = Field(None, min_length=1, max_length=255)
    stream_namespace: Optional[str] = Field(None, max_length=255)
    destination_table_name: Optional[str] = Field(None, max_length=255)
    destination_schema_name: Optional[str] = Field(None, max_length=255)
    primary_keys: Optional[List[str]] = None
    cursor_field: Optional[str] = Field(None, max_length=255)
    selected_columns: Optional[List[str]] = None
    column_mapping: Optional[Dict[str, str]] = None
    transform_steps: Optional[Dict[str, Any]] = None  # updates transform_overrides
    is_enabled: Optional[bool] = None


class StreamResponse(BaseModel):
    """Schema for stream response — maps from DB model columns"""
    
    stream_id: UUID
    connection_id: UUID
    stream_name: Optional[str] = None
    stream_namespace: Optional[str] = None
    source_table_name: Optional[str] = None
    source_schema_name: Optional[str] = None
    destination_table_name: Optional[str] = None
    destination_schema_name: Optional[str] = None
    sync_mode: Optional[str] = None
    primary_keys: Optional[List[str]] = Field(default_factory=list)
    cursor_field: Optional[str] = None
    selected_columns: Optional[List[str]] = None
    column_mapping: Optional[Dict[str, Any]] = None
    transform_overrides: Optional[Dict[str, Any]] = None  # full transform spec from UI
    is_enabled: bool = True
    created_at: Optional[datetime] = None
    updated_at: Optional[datetime] = None
    
    class Config:
        from_attributes = True
    
    @model_validator(mode="before")
    @classmethod
    def map_model_fields(cls, data):
        """Map ORM model columns to response field names"""
        if hasattr(data, 'source_table_name'):
            # ORM object with new column names
            return {
                'stream_id': data.stream_id,
                'connection_id': data.connection_id,
                'stream_name': getattr(data, 'stream_name', None),
                'stream_namespace': getattr(data, 'stream_namespace', None),
                'source_table_name': getattr(data, 'source_table_name', None),
                'source_schema_name': getattr(data, 'source_schema_name', None),
                'destination_table_name': getattr(data, 'destination_table_name', None),
                'destination_schema_name': getattr(data, 'destination_schema_name', None),
                'sync_mode': data.sync_mode,
                'primary_keys': data.primary_keys if isinstance(data.primary_keys, list) else [],
                'cursor_field': getattr(data, 'cursor_field', None),
                'selected_columns': getattr(data, 'selected_columns', None),
                'column_mapping': getattr(data, 'column_mapping', None),
                'transform_overrides': getattr(data, 'transform_overrides', None),
                'is_enabled': data.is_enabled if data.is_enabled is not None else True,
                'created_at': getattr(data, 'created_at', None),
                'updated_at': getattr(data, 'updated_at', None),
            }
        return data


# ===========================
# Connection Schemas
# ===========================

class ConnectionBase(BaseModel):
    """Base schema for connection configuration"""
    
    connection_name: str = Field(..., min_length=1, max_length=255, description="Unique connection name")
    source_id: UUID = Field(..., description="Source configuration ID")
    destination_id: UUID = Field(..., description="Destination configuration ID")
    
    # Resource Limits
    resource_limits: Dict[str, Any] = Field(
        default_factory=dict,
        description="Resource constraints (max_memory, max_cpu, max_parallelism)"
    )
    

class ConnectionCreate(ConnectionBase):
    """Schema for creating a new connection. It streams changes; there are no scheduled syncs."""
    
    sync_type: Literal["CDC"] = "CDC"
    sync_mode: Literal["cdc"] = "cdc"
    status: Optional[str] = Field("draft", description="Initial status: draft, active, paused, inactive")
    streams: Optional[List[StreamCreate]] = Field(None, description="Initial stream configurations")
    
    @field_validator("status")
    @classmethod
    def validate_status(cls, v: Optional[str]) -> str:
        """Validate status"""
        if v and v not in ["draft", "active", "paused", "inactive"]:
            raise ValueError("Status must be one of: draft, active, paused, inactive")
        return v or "draft"


class ConnectionUpdate(BaseModel):
    """Schema for updating a connection.

    Unknown keys are rejected with HTTP 422 (``extra="forbid"``) so silently-dropped fields cannot mask
    operator intent (v1.3.6 Bug #11).
    """
    model_config = ConfigDict(extra="forbid")

    connection_name: Optional[str] = Field(None, min_length=1, max_length=255)
    resource_limits: Optional[Dict[str, Any]] = None
    status: Optional[str] = None
    
    @field_validator("status")
    @classmethod
    def validate_status(cls, v: Optional[str]) -> Optional[str]:
        """Validate status"""
        if v and v not in ["draft", "active", "paused", "inactive"]:
            raise ValueError("Status must be one of: draft, active, paused, inactive")
        return v


class ConnectionResponse(ConnectionBase):
    """Schema for connection response"""
    
    connection_id: UUID
    status: str
    sync_mode: Optional[str] = None
    sync_type: Optional[str] = None
    
    # Tenant Information
    sub_tenant_id: Optional[UUID] = None
    bank_id: Optional[UUID] = None
    
    # Timestamps
    created_at: datetime
    updated_at: datetime
    is_deleted: bool = False
    deleted_at: Optional[datetime] = None
    
    # Related Objects
    source: Optional[Any] = None
    destination: Optional[Any] = None
    streams: Optional[List[StreamResponse]] = None
    
    @field_validator("source", mode="before")
    @classmethod
    def serialize_source(cls, v):
        if v is None:
            return None
        if isinstance(v, dict):
            return v
        return {
            "source_id": str(v.source_id),
            "source_name": v.source_name,
            "status": v.status,
            "connector_type": getattr(v, 'connector_type', None) or (
                v.connector_definition.connector_type
                if getattr(v, 'connector_definition', None) else None
            ),
        }
    
    @field_validator("destination", mode="before")
    @classmethod
    def serialize_destination(cls, v):
        if v is None:
            return None
        if isinstance(v, dict):
            return v
        return {
            "destination_id": str(v.destination_id),
            "destination_name": v.destination_name,
            "status": v.status,
            "connector_type": getattr(v, 'connector_type', None) or (
                v.connector_definition.connector_type
                if getattr(v, 'connector_definition', None) else None
            ),
        }
    
    class Config:
        from_attributes = True


class ConnectionListResponse(BaseModel):
    """Schema for paginated connection list"""

    connections: List[ConnectionResponse]
    total: int
    page: int
    page_size: int
    total_pages: int


# ===========================
# Connection Actions Schemas
# ===========================

class ConnectionActivateRequest(BaseModel):
    """Schema for activating a connection"""
    
    validate_first: bool = Field(True, description="Validate before activation")


class ConnectionActivateResponse(BaseModel):
    """Schema for connection activation response"""
    
    connection_id: UUID
    status: str
    message: str
    activated_at: datetime


class SyncTriggerResponse(BaseModel):
    """Schema for sync trigger response"""
    
    connection_id: UUID
    message: str
    triggered_at: datetime


# ===========================
# Connection Statistics Schemas
# ===========================

class ConnectionStats(BaseModel):
    """Schema for connection usage statistics"""
    
    connection_id: UUID
    connection_name: str
    status: str
    
    last_sync_at: Optional[datetime] = Field(None, description="The last commit; null when not reported")
    total_rows_synced: Optional[int] = Field(None, description="Changes applied since the sink started; null when not reported")
    
    # Stream Statistics
    total_streams: int = Field(0, description="Total configured streams")
    active_streams: int = Field(0, description="Currently syncing streams")
    
    # Frontend display fields
    events_per_hour: Optional[int] = Field(None, description="Events per hour; null when not reported")
    lag_seconds: Optional[float] = Field(None, description="Current replication lag in seconds; null when unknown")
    lag_events: Optional[int] = Field(None, description="Change events waiting to be applied; null when unknown")
    sink_errors: Optional[int] = Field(None, description="Failed commit attempts since the sink started; null if not reported")
    sink_last_error: Optional[str] = Field(None, description="The sink's most recent error; null if none or not reported")
    commits: Optional[int] = Field(None, description="Batches committed since the sink started; null if not reported")
    last_commit_at: Optional[datetime] = Field(None, description="The sink's last commit; null if not reported")
    initial_load_failed: bool = Field(False, description="Initial load failed and has not completed since")
