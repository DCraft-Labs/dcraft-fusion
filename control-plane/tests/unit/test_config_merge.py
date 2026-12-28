import uuid

from app.utils.config_merge import merge_config, merge_security_config, strip_secrets


def test_update_keeps_settings_the_form_does_not_send():
    current = {"replica_set": "rs0", "read_preference": "secondary", "auth_source": "admin"}
    assert merge_config(current, {"auth_source": "bench"}) == {**current, "auth_source": "bench"}


def test_none_removes_a_key():
    assert merge_config({"publication": "p", "slot": "s"}, {"publication": None}) == {"slot": "s"}


def test_blank_secret_keeps_the_stored_one():
    current = {"tunnel_host": "h", "tunnel_password": "kept", "tunnel_passphrase": "kept2"}
    merged = merge_security_config(current, {"tunnel_host": "h2"})
    assert merged == {"tunnel_host": "h2", "tunnel_password": "kept", "tunnel_passphrase": "kept2"}


def test_empty_object_switches_the_feature_off():
    assert merge_security_config({"ssl_mode": "verify-full", "ssl_ca": "x"}, {}) == {}


def test_secrets_are_not_returned():
    cfg = {"tunnel_host": "h", "tunnel_password": "a", "tunnel_private_key": "b", "ssl_key": "c", "ssl_ca": "d"}
    assert strip_secrets(cfg) == {"tunnel_host": "h", "ssl_ca": "d"}


def test_destination_ssh_config_can_be_saved():
    """ssh_config is a read-only property; the update handler must write connection_config."""
    from app.models.source_destination import Destination

    d = Destination(destination_id=uuid.uuid4(), connection_config={"ssh_config": {"tunnel_password": "kept"}})
    cfg = dict(d.connection_config)
    cfg["ssh_config"] = merge_security_config(cfg.get("ssh_config"), {"tunnel_host": "h"})
    d.connection_config = cfg
    assert d.ssh_config == {"tunnel_host": "h", "tunnel_password": "kept"}


def test_certificates_saved_under_old_names_are_migrated():
    merged = merge_security_config({"ca_cert": "ca", "client_key": "k"}, {"ssl_mode": "verify-full"})
    assert merged == {"ssl_ca": "ca", "ssl_key": "k", "ssl_mode": "verify-full"}


def test_destination_config_hides_secrets_and_keeps_blank_ones():
    from app.utils.config_merge import drop_blank_secrets, redact_destination_config

    stored = {"warehouse": "s3://w", "aws_access_key_id": "id", "aws_secret_access_key": "s",
              "password_encrypted": "p", "ssh_config": {"tunnel_host": "h", "tunnel_password": "t"}}
    assert redact_destination_config(stored) == {
        "warehouse": "s3://w", "aws_access_key_id": "id", "ssh_config": {"tunnel_host": "h"}}
    assert drop_blank_secrets({"aws_secret_access_key": "", "warehouse": "s3://x"}) == {"warehouse": "s3://x"}
