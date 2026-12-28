# Connector Definition Tests

Comprehensive integration tests for connector definition management API.

## Test Coverage

- List connectors with filtering, search and pagination
- Get one connector

## Running Tests

### With PostgreSQL Database
```bash
# Start PostgreSQL
docker-compose up -d postgres

# Run migrations
alembic upgrade head

# Run tests
PYTHONPATH=. pytest tests/test_connectors/ -v
```

### Test Requirements
- PostgreSQL database (UUID support required)
- Authentication system configured
- Test database access

## Test Fixtures

- `sample_connector` - MySQL Source connector
- `sample_destination_connector` - PostgreSQL Destination connector  
- `sample_connector_version` - Version 1.0.0
- `admin_token` - Superadmin access token
- `user_token` - Regular user access token
- `admin_headers` - Admin authorization headers
- `user_headers` - User authorization headers

## Manual Testing

Test API endpoints:
```bash
# List connectors
curl http://localhost:8000/api/v1/connector-definitions \\
  -H "Authorization: Bearer <token>"

# Get connector
curl http://localhost:8000/api/v1/connector-definitions/{connector_id} \\
  -H "Authorization: Bearer <token>"
```

## Note on SQLite

SQLite does not support native UUID types. Tests must be run with PostgreSQL for full compatibility with the production schema.
