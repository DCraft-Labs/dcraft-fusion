"""The control plane asks policyd over https."""
import pytest

from app.config import settings
from app.services.platform import policyd


def test_only_a_certificate_we_trust_will_do(world, monkeypatch):
    from app.main import app

    port, cert = app.state.policyd_tls
    monkeypatch.setattr(settings, "POLICYD_URL", f"https://127.0.0.1:{port}")
    with pytest.raises(policyd.Unavailable):
        policyd.countries(["eu-west-1"])
    monkeypatch.setattr(settings, "POLICYD_CA_FILE", str(cert) + ".missing")
    with pytest.raises(policyd.Unavailable, match="POLICYD_CA_FILE"):
        policyd.countries(["eu-west-1"])
    monkeypatch.setattr(settings, "POLICYD_CA_FILE", str(cert))
    assert policyd.countries(["eu-west-1"]) == {"eu-west-1": "ie"}
