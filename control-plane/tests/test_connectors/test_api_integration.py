"""Integration tests for connector definition API endpoints"""
import pytest
from fastapi import status


class TestListConnectors:
    """Test listing connector definitions"""
    
    def test_list_connectors_success(self, client, admin_headers, sample_connector):
        """Test successful connector list"""
        response = client.get("/api/v1/connector-definitions", headers=admin_headers)
        
        assert response.status_code == status.HTTP_200_OK
        data = response.json()
        assert "connectors" in data
        assert "total" in data
        assert data["total"] >= 1
        assert len(data["connectors"]) >= 1
    
    def test_list_connectors_filter_by_category(self, client, admin_headers, sample_connector, sample_destination_connector):
        """Test filtering by category"""
        response = client.get("/api/v1/connector-definitions?category=source", headers=admin_headers)
        
        assert response.status_code == status.HTTP_200_OK
        data = response.json()
        for connector in data["connectors"]:
            assert connector["category"] == "source"
    
    def test_list_connectors_filter_by_type(self, client, admin_headers, sample_connector):
        """Test filtering by connector type"""
        response = client.get("/api/v1/connector-definitions?connector_type=mysql", headers=admin_headers)
        
        assert response.status_code == status.HTTP_200_OK
        data = response.json()
        for connector in data["connectors"]:
            assert connector["connector_type"] == "mysql"
    
    def test_list_connectors_filter_by_cdc(self, client, admin_headers, sample_connector):
        """Test filtering by CDC support"""
        response = client.get("/api/v1/connector-definitions?supports_cdc=true", headers=admin_headers)
        
        assert response.status_code == status.HTTP_200_OK
        data = response.json()
        for connector in data["connectors"]:
            assert connector["supports_cdc"] is True
    
    def test_list_connectors_search(self, client, admin_headers, sample_connector):
        """Test search functionality"""
        response = client.get("/api/v1/connector-definitions?search=MySQL", headers=admin_headers)
        
        assert response.status_code == status.HTTP_200_OK
        data = response.json()
        assert data["total"] >= 1
    
    def test_list_connectors_pagination(self, client, admin_headers, sample_connector):
        """Test pagination"""
        response = client.get("/api/v1/connector-definitions?page=1&page_size=10", headers=admin_headers)
        
        assert response.status_code == status.HTTP_200_OK
        data = response.json()
        assert data["page"] == 1
        assert data["page_size"] == 10
    
    def test_list_connectors_without_auth(self, client, sample_connector):
        """Test listing without authentication"""
        response = client.get("/api/v1/connector-definitions")
        
        assert response.status_code == status.HTTP_403_FORBIDDEN


class TestGetConnector:
    """Test getting connector definition"""
    
    def test_get_connector_success(self, client, admin_headers, sample_connector):
        """Test successful connector retrieval"""
        response = client.get(f"/api/v1/connector-definitions/{sample_connector.connector_id}", headers=admin_headers)
        
        assert response.status_code == status.HTTP_200_OK
        data = response.json()
        assert data["connector_id"] == str(sample_connector.connector_id)
        assert data["connector_name"] == sample_connector.connector_name
    
    def test_get_connector_not_found(self, client, admin_headers):
        """Test getting non-existent connector"""
        from uuid import uuid4
        response = client.get(f"/api/v1/connector-definitions/{uuid4()}", headers=admin_headers)
        
        assert response.status_code == status.HTTP_404_NOT_FOUND
    
    def test_get_connector_without_auth(self, client, sample_connector):
        """Test getting connector without authentication"""
        response = client.get(f"/api/v1/connector-definitions/{sample_connector.connector_id}")
        
        assert response.status_code == status.HTTP_403_FORBIDDEN
