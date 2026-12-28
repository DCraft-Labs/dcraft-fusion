"""Application configuration"""

from pydantic_settings import BaseSettings
from pydantic import model_validator
from typing import FrozenSet, List, Literal, Optional


# Source types the Rust capture worker can load, by every name in use.
CAPTURE_SOURCE_TYPES = {
    "mongodb": "mongodb", "mongo": "mongodb",
    "mysql": "mysql", "mysql-binlog": "mysql", "mariadb": "mysql",
    "postgres": "postgres", "postgresql": "postgres",
}


class Settings(BaseSettings):
    """Application settings"""
    
    # Database — can be set directly OR constructed from individual components.
    # Kubernetes envFrom ConfigMaps do NOT interpolate $(VAR) syntax, so we
    # read POSTGRES_* vars injected individually via common_secret / config.
    DATABASE_URL: str = ""
    POSTGRES_DB_USERNAME: str = ""
    POSTGRES_DB_PASSWORD: str = ""
    POSTGRES_HOST: str = "localhost"
    POSTGRES_PORT: str = "5432"
    POSTGRES_DB: str = "fusion_cdc_metadata"
    ALLOW_PUBLIC_REGISTRATION: bool = False
    # Failed sign-ins from one address in 15 minutes before it has to wait. 0: no limit.
    SIGN_IN_FAILURES_PER_ADDRESS: int = 50
    # Proxies between the people and this service: 1 is the console's own, add one for an ingress or a
    # load balancer that writes X-Forwarded-For. Too few, and everybody shares the address of a proxy.
    PROXIES_IN_FRONT: int = 1

    @model_validator(mode="after")
    def build_database_url(self) -> "Settings":
        """Construct DATABASE_URL from individual Postgres vars when not explicitly set."""
        if (
            not self.DATABASE_URL
            or "localhost" in self.DATABASE_URL
            or "$(POSTGRES_DB_USERNAME)" in self.DATABASE_URL
        ):
            if self.POSTGRES_DB_USERNAME and self.POSTGRES_DB_PASSWORD:
                object.__setattr__(
                    self,
                    "DATABASE_URL",
                    f"postgresql://{self.POSTGRES_DB_USERNAME}:{self.POSTGRES_DB_PASSWORD}"
                    f"@{self.POSTGRES_HOST}:{self.POSTGRES_PORT}/{self.POSTGRES_DB}",
                )
            elif not self.DATABASE_URL:
                # Fall back to dev default
                object.__setattr__(
                    self,
                    "DATABASE_URL",
                    "postgresql://fusion_user:fusion_password@localhost:5432/fusion_cdc_metadata",
                )
        return self

    # Redis
    REDIS_URL: str = "redis://localhost:6379/0"
    REDIS_PASSWORD: str = ""

    @model_validator(mode="after")
    def inject_redis_password(self) -> "Settings":
        """Inject REDIS_PASSWORD into REDIS_URL when not already embedded."""
        if self.REDIS_PASSWORD and "@" not in self.REDIS_URL:
            url = self.REDIS_URL
            scheme = url.split("://")[0]
            rest = url.split("://", 1)[1]
            object.__setattr__(self, "REDIS_URL", f"{scheme}://:{self.REDIS_PASSWORD}@{rest}")
        return self
    
    # Keycloak
    KEYCLOAK_SERVER_URL: str = "http://localhost:8080"
    KEYCLOAK_REALM: str = "fusion"
    KEYCLOAK_CLIENT_ID: str = "fusion-cdc"
    KEYCLOAK_CLIENT_SECRET: str = ""

    # JWT — the default is a known public string. Unless APP_ENV names a
    # development environment, we fail fast at startup if the operator has not
    # overridden it. This prevents anyone with the source from minting valid tokens.
    JWT_SECRET_KEY: str = "your-super-secret-jwt-key-change-this-in-production"
    JWT_ALGORITHM: str = "HS256"
    JWT_EXPIRATION_MINUTES: int = 30

    # Encryption (for sensitive credentials at rest). Default is a known
    # public string — fail fast in non-dev if not overridden so credentials
    # cannot be decrypted by anyone with the source.
    ENCRYPTION_KEY: str = "your-32-byte-encryption-key-for-aes256"

    # Internal worker API auth (shared secret). Empty = disabled, which is
    # fine for dev/test but means any pod can call /internal/heartbeat,
    # /internal/checkpoint, /internal/event-failed in production. Fail fast
    # in non-dev if unset.
    WORKER_SHARED_SECRET: str = ""

    # The policy service. One policyd serves one customer.
    POLICYD_URL: str = "http://localhost:8181"
    POLICYD_TOKEN: str = ""
    POLICYD_CA_FILE: str = ""  # for https with a certificate of your own; empty: the usual authorities

    # The service that reads and writes systems without a worker of their own (app/connectors).
    CONNECT_URL: str = "http://localhost:8183"
    # lakeops reads the copies in this installation's own storage for the table checks. Empty: it is switched off.
    LAKEOPS_URL: str = ""
    # The service that searches in vector stores for people and agents, and applies their rights.
    SEARCH_URL: str = "http://localhost:8185"
    # Days that the log of questions is kept.
    SEARCH_LOG_DAYS: int = 180
    # Lets people sign in to cloud storage as the connect service itself. Everybody who may add a
    # source can then read whatever that identity can read: only for installations with one customer.
    CONNECT_OWN_IDENTITY: bool = False

    # Key for the hashes of erased people: 32 bytes or more, the same value for the control
    # plane, the sink and lakeops. Changing it makes the "do not load again" list useless.
    PERSON_HASH_KEY: str = ""

    # CDC Worker HTTP URL for direct start-streaming notification
    WORKER_CONTROL_URL: str = ""
    CDC_WORKER_URL: str = "http://localhost:8081"


    # The first administrator, created only while there are no users.
    ADMIN_USERNAME: str = "admin"
    ADMIN_EMAIL: str = "admin@example.com"
    ADMIN_PASSWORD: str = ""

    # Application
    APP_ENV: str = "production"  # unset is the strict case: only who says "development" gets the open defaults
    APP_PORT: int = 8000
    LOG_LEVEL: str = "INFO"


    # Source types whose first load the Rust capture worker does, for example
    # "mongodb,mysql,postgres". "mysql" covers MariaDB. A connection from another type is refused when it
    # starts, because nobody would load its tables (PostgreSQL destinations written "inline" excepted).
    CAPTURE_FIRST_LOAD: str = ""

    @property
    def capture_first_load_types(self) -> FrozenSet[str]:
        names = (n.strip().lower() for n in self.CAPTURE_FIRST_LOAD.split(","))
        return frozenset(CAPTURE_SOURCE_TYPES[n] for n in names if n)

    def capture_loads_type(self, connector_type: Optional[str]) -> bool:
        return CAPTURE_SOURCE_TYPES.get((connector_type or "").lower()) in self.capture_first_load_types

    @model_validator(mode="after")
    def check_capture_first_load(self) -> "Settings":
        try:
            self.capture_first_load_types
        except KeyError as exc:
            raise ValueError(
                f"CAPTURE_FIRST_LOAD: {exc.args[0]!r} is not a type the capture worker can load; "
                "use mongodb, mysql (also for MariaDB) or postgres"
            ) from None
        return self

    # Periodic re-introspection interval (spec §3: "e.g. daily")
    SCHEMA_REINTROSPECT_INTERVAL_HOURS: int = 24

    # Alert delivery. Email is off until SMTP_HOST and SMTP_FROM are set.
    SMTP_HOST: str = ""
    SMTP_PORT: int = 587
    SMTP_USERNAME: str = ""
    SMTP_PASSWORD: str = ""
    SMTP_FROM: str = ""
    SMTP_SECURITY: Literal["starttls", "ssl", "none"] = "starttls"
    # Internal host names that alert webhooks may reach, separated by commas. All other internal addresses are refused.
    ALERT_ALLOWED_INTERNAL_HOSTS: str = ""
    # Addresses of lakes, storage and databases that customers type may not lead to this installation or its machine.
    # Exceptions, as host or host:port, and more networks of this installation, as 10.1.0.0/16; both separated by commas.
    ALLOWED_INTERNAL_HOSTS: str = ""
    INTERNAL_NETWORKS: str = ""
    # The catalog and storage of this installation, the same values as at the lake sink. Every customer may use them.
    CATALOG_URI: str = ""
    S3_ENDPOINT: str = ""
    # The lake writers have storage keys of this installation for destinations without keys. The control plane never gets
    # them, so it says that it cannot test the storage instead of calling it broken.
    LAKE_KEYS: bool = False
    # Lets lake destinations without keys use the cloud identity (AWS, Google) of the lake sink, lakeops and the control
    # plane. Everybody who may add a destination can then reach what that identity can: only for one customer.
    LAKE_OWN_IDENTITY: bool = False
    # The same variable as the capture worker: above this share of its memory in Redis, capture waits.
    STREAM_MAX_REDIS_MEM_PCT: int = 60
    # Compare the newest rows, the row counts and the empty values of every table with its source.
    TABLE_CHECKS: bool = True
    # Address of the console, for the link in a message, for example https://fusion.example.com
    CONSOLE_URL: str = ""

    # CORS
    CORS_ORIGINS: str = "http://localhost:3000,http://localhost:5173,http://localhost:5174"

    @property
    def cors_origins_list(self) -> List[str]:
        return [origin.strip() for origin in self.CORS_ORIGINS.split(",")]

    @model_validator(mode="after")
    def fail_fast_on_default_secrets_in_production(self) -> "Settings":
        """Fail fast if production secrets are unset or still at default."""
        dev_envs = {"dev", "development", "local", "test", "testing", "ci"}
        env = (self.APP_ENV or "").strip().lower()
        if env in dev_envs:
            return self

        if (
            not self.JWT_SECRET_KEY
            or self.JWT_SECRET_KEY
            == "your-super-secret-jwt-key-change-this-in-production"
        ):
            raise RuntimeError(
                "JWT_SECRET_KEY must be set to a non-default value in "
                f"production (APP_ENV={env}). On your own computer you can set APP_ENV=development"
            )

        if (
            not self.ENCRYPTION_KEY
            or self.ENCRYPTION_KEY == "your-32-byte-encryption-key-for-aes256"
        ):
            raise RuntimeError(
                "ENCRYPTION_KEY must be set to a non-default value in "
                f"production (APP_ENV={env}). On your own computer you can set APP_ENV=development"
            )

        if not self.WORKER_SHARED_SECRET:
            raise RuntimeError(
                "WORKER_SHARED_SECRET must be set in production to protect "
                "internal APIs (/internal/heartbeat, /internal/checkpoint, "
                "/internal/event-failed)"
            )

        return self

    class Config:
        env_file = ".env"
        case_sensitive = True
        extra = "ignore"  # Allow extra fields from .env


settings = Settings()

# Module-level aliases used by test suites and legacy imports
JWT_SECRET_KEY = settings.JWT_SECRET_KEY
JWT_ALGORITHM = settings.JWT_ALGORITHM
JWT_EXPIRATION_MINUTES = settings.JWT_EXPIRATION_MINUTES
