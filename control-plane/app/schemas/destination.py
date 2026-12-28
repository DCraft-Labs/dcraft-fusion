"""Pydantic schemas for Destination configuration"""

from datetime import datetime
from typing import Optional, Dict, Any, List
from uuid import UUID

from pydantic import BaseModel, Field, field_validator

from app.utils.config_merge import redact_destination_config, strip_secrets


# ===========================
# Base Schemas
# ===========================

class DestinationBase(BaseModel):
    """Base schema for destination configuration"""
    
    destination_name: str = Field(..., min_length=1, max_length=255, description="Unique destination name")
    connector_definition_id: UUID = Field(..., description="Connector definition ID")
    
    # Database/Warehouse Connection
    host: Optional[str] = Field(None, max_length=500, description="Database host")
    port: Optional[int] = Field(None, ge=1, le=65535, description="Database port")
    database_name: Optional[str] = Field(None, max_length=255, description="Database name")
    schema_name: Optional[str] = Field(None, max_length=255, description="Schema name")
    username: Optional[str] = Field(None, max_length=255, description="Username")
    password: Optional[str] = Field(None, description="Password (will be encrypted)")
    
    # Cloud Storage
    bucket_name: Optional[str] = Field(None, max_length=500, description="S3/GCS/Azure bucket name")
    region: Optional[str] = Field(None, max_length=100, description="Cloud region")
    path_prefix: Optional[str] = Field(None, max_length=1000, description="Path prefix in storage")
    
    # SSL/Security
    ssl_enabled: bool = Field(False, description="Enable SSL/TLS")
    ssl_config: Dict[str, Any] = Field(default_factory=dict, description="SSL/TLS config: ssl_mode, ssl_ca, ssl_cert, ssl_key")
    ssh_config: Optional[Dict[str, Any]] = Field(default_factory=dict, description="SSH tunnel config: tunnel_host, tunnel_port, tunnel_username, tunnel_auth_method, tunnel_password/tunnel_private_key, tunnel_passphrase")
    
    # Format Configuration (for file-based destinations)
    output_format: Optional[str] = Field(None, description="Output format: parquet, avro, json, csv")
    compression: Optional[str] = Field(None, description="Compression: gzip, snappy, lz4, zstd")
    
    # Additional Configuration
    config: Dict[str, Any] = Field(default_factory=dict, description="Additional connector-specific config")


class DestinationCreate(DestinationBase):
    """Schema for creating a new destination"""
    
    connector_version: str = Field(..., description="Connector version to use")
    status: Optional[str] = Field("draft", description="Initial status: draft, active, inactive")
    
    @field_validator("status")
    @classmethod
    def validate_status(cls, v: Optional[str]) -> str:
        """Validate status values"""
        if v and v not in ["draft", "active", "inactive"]:
            raise ValueError("Status must be one of: draft, active, inactive")
        return v or "draft"
    
    @field_validator("output_format")
    @classmethod
    def validate_output_format(cls, v: Optional[str]) -> Optional[str]:
        """Validate output format values"""
        if v and v not in ["parquet", "avro", "json", "csv", "orc"]:
            raise ValueError("Output format must be one of: parquet, avro, json, csv, orc")
        return v
    
    @field_validator("compression")
    @classmethod
    def validate_compression(cls, v: Optional[str]) -> Optional[str]:
        """Validate compression values"""
        if v and v not in ["gzip", "snappy", "lz4", "zstd", "bzip2", "none"]:
            raise ValueError("Compression must be one of: gzip, snappy, lz4, zstd, bzip2, none")
        return v


class DestinationUpdate(BaseModel):
    """Schema for updating a destination"""
    
    destination_name: Optional[str] = Field(None, min_length=1, max_length=255)
    host: Optional[str] = Field(None, max_length=500)
    port: Optional[int] = Field(None, ge=1, le=65535)
    database_name: Optional[str] = Field(None, max_length=255)
    schema_name: Optional[str] = Field(None, max_length=255)
    username: Optional[str] = Field(None, max_length=255)
    password: Optional[str] = None
    bucket_name: Optional[str] = Field(None, max_length=500)
    region: Optional[str] = Field(None, max_length=100)
    path_prefix: Optional[str] = Field(None, max_length=1000)
    ssl_enabled: Optional[bool] = None
    ssl_config: Optional[Dict[str, Any]] = None
    ssh_config: Optional[Dict[str, Any]] = None
    output_format: Optional[str] = None
    compression: Optional[str] = None
    config: Optional[Dict[str, Any]] = None
    status: Optional[str] = None
    connector_version: Optional[str] = None
    
    @field_validator("status")
    @classmethod
    def validate_status(cls, v: Optional[str]) -> Optional[str]:
        """Validate status values"""
        if v and v not in ["draft", "active", "inactive"]:
            raise ValueError("Status must be one of: draft, active, inactive")
        return v


class DestinationResponse(DestinationBase):
    """Schema for destination response"""
    
    destination_id: UUID
    connector_version: str
    status: str
    password: Optional[str] = Field("********", description="Password is always masked")
    
    # Full connection config (contains all stored fields including Spark/Iceberg config)
    connection_config: Optional[Dict[str, Any]] = None
    
    # Connection Test Info
    connection_test_status: Optional[str] = None
    connection_test_error: Optional[str] = None
    connection_test_at: Optional[datetime] = None
    
    # Tenant Information
    sub_tenant_id: Optional[UUID] = None
    bank_id: Optional[UUID] = None
    
    # Timestamps
    created_at: datetime
    updated_at: datetime
    is_deleted: bool = False
    deleted_at: Optional[datetime] = None
    
    # Related Objects
    connector_definition: Optional[Any] = None
    
    @field_validator('ssl_config', 'ssh_config', mode='after', check_fields=False)
    @classmethod
    def drop_secrets(cls, v):
        return strip_secrets(v)

    @field_validator('connection_config', mode='after')
    @classmethod
    def redact_config(cls, v):
        return redact_destination_config(v)

    @field_validator('connector_definition', mode='before')
    @classmethod
    def convert_connector_def(cls, v):
        if v is None:
            return None
        if isinstance(v, dict):
            return v
        # Convert ORM object to dict
        return {
            "connector_id": str(v.connector_id) if hasattr(v, 'connector_id') else None,
            "connector_name": v.connector_name if hasattr(v, 'connector_name') else None,
            "connector_type": v.connector_type if hasattr(v, 'connector_type') else None,
            "category": v.category if hasattr(v, 'category') else None,
        }
    
    class Config:
        from_attributes = True


class DestinationListResponse(BaseModel):
    """Schema for paginated destination list"""
    
    destinations: List[DestinationResponse]
    total: int
    page: int
    page_size: int
    total_pages: int


# ===========================
# Connection Testing Schemas
# ===========================

class ConnectionTestRequest(BaseModel):
    """Schema for testing destination connection with optional overrides"""
    
    host: Optional[str] = None
    port: Optional[int] = Field(None, ge=1, le=65535)
    database_name: Optional[str] = None
    schema_name: Optional[str] = None
    username: Optional[str] = None
    password: Optional[str] = None
    bucket_name: Optional[str] = None
    region: Optional[str] = None
    ssl_enabled: Optional[bool] = None
    ssl_config: Optional[Dict[str, Any]] = None


class ConnectionTestResponse(BaseModel):
    """Schema for connection test result"""

    status: str = Field(..., description="success or failed")
    message: str
    error_details: Optional[str] = None
    connection_test_at: datetime
    latency_ms: Optional[int] = None
    # Iceberg (and other multi-check destinations) return a per-check breakdown
    # that the frontend renders as a checklist. Each item: {label, ok, message}.
    checks: Optional[List[Dict[str, Any]]] = None
    # Iceberg-specific structured fields (ignored by non-Iceberg clients).
    catalog_reachable: Optional[bool] = None
    warehouse_reachable: Optional[bool] = None
    auth_ok: Optional[bool] = None


# ===========================
# Destination Statistics Schemas
# ===========================

class DestinationStats(BaseModel):
    """Schema for destination usage statistics"""
    
    destination_id: UUID
    destination_name: str
    
    # Connection Statistics
    total_connections: int = Field(0, description="Total connections using this destination")
    active_connections: int = Field(0, description="Currently active connections")
    
    changes_applied: Optional[int] = Field(None, description="Changes applied since the sinks started; null when not reported")
    last_commit_at: Optional[datetime] = Field(None, description="The latest commit; null when not reported")
