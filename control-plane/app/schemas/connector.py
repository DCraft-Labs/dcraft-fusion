"""
Pydantic schemas for Connector Definitions
Request/response models for connector management
"""
from pydantic import BaseModel, Field, validator
from typing import Optional, List, Dict, Any
from uuid import UUID
from datetime import datetime


# ============================================================================
# Connector Definition Schemas
# ============================================================================

class ConnectorDefinitionBase(BaseModel):
    """Base connector definition schema"""
    connector_name: str = Field(..., min_length=3, max_length=255)
    connector_type: str = Field(..., max_length=50, description="Type: mysql, postgres, kafka, s3, etc.")
    category: str = Field(..., description="Category: source or destination")
    latest_version: str = Field(..., max_length=50)
    default_config: Dict[str, Any] = Field(default_factory=dict)
    required_fields: List[str] = Field(default_factory=list)
    optional_fields: List[str] = Field(default_factory=list)
    default_resource_limits: Dict[str, Any] = Field(default_factory=dict)
    supports_cdc: bool = Field(default=False)
    supports_full_refresh: bool = Field(default=True)
    supports_incremental: bool = Field(default=False)
    documentation_url: Optional[str] = Field(None, max_length=1000)
    icon_url: Optional[str] = Field(None, max_length=1000)
    
    @validator('category')
    def validate_category(cls, v):
        """Validate category is source or destination"""
        if v not in ['source', 'destination']:
            raise ValueError('Category must be either "source" or "destination"')
        return v


class ConnectorDefinitionResponse(ConnectorDefinitionBase):
    """Connector definition response"""
    connector_id: UUID
    is_active: bool
    created_at: datetime
    updated_at: datetime
    created_by: Optional[UUID]
    # Number of sources + destinations using this connector definition.
    # Computed by the list endpoint so the UI can show "Used by: N" without
    # a follow-up /stats call per connector.
    usage_count: int = Field(default=0)

    class Config:
        from_attributes = True


class ConnectorDefinitionListResponse(BaseModel):
    """List of connector definitions"""
    connectors: List[ConnectorDefinitionResponse]
    total: int
    page: int
    page_size: int
