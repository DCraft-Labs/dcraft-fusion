"""An installation that does not say what it is gets the strict rules."""
import pytest

from app.config import Settings


@pytest.fixture
def start(monkeypatch):
    def start(**env):
        for name in ("APP_ENV", "JWT_SECRET_KEY", "ENCRYPTION_KEY", "WORKER_SHARED_SECRET"):
            monkeypatch.delenv(name, raising=False)
        for name, value in env.items():
            monkeypatch.setenv(name, value)
        return Settings(_env_file=None)
    return start


@pytest.mark.parametrize("env", [{}, {"APP_ENV": ""}, {"APP_ENV": "production"}, {"APP_ENV": "prod-eu"}])
def test_the_public_signing_key_stops_the_start(start, env):
    with pytest.raises(RuntimeError, match="JWT_SECRET_KEY"):
        start(**env)


def test_an_unset_worker_secret_stops_the_start(start):
    with pytest.raises(RuntimeError, match="WORKER_SHARED_SECRET"):
        start(JWT_SECRET_KEY="a" * 32, ENCRYPTION_KEY="b" * 32)
    assert start(JWT_SECRET_KEY="a" * 32, ENCRYPTION_KEY="b" * 32, WORKER_SHARED_SECRET="c" * 32).APP_ENV == "production"


def test_who_says_development_needs_no_secrets(start):
    assert start(APP_ENV="development").APP_ENV == "development"
