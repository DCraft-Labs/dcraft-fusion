import pytest

from connectors.mongodb import _uri
from connectors.mysql import _ssh_tunnel_ctx
from connectors.ssh_login import known_host_key, login


def test_a_server_that_nobody_confirmed_is_not_called():
    with pytest.raises(ValueError, match="not confirmed"):
        with _ssh_tunnel_ctx({"tunnel_host": "bastion", "tunnel_auth_method": "password", "tunnel_password": "x"}, "db", 3306):
            pass
    with pytest.raises(ValueError, match="cannot be read"):
        known_host_key({"tunnel_host": "bastion", "tunnel_host_key": "ssh-rsa nonsense"})


def test_an_unreadable_private_key_is_not_repeated():
    with pytest.raises(ValueError) as found:
        login({"tunnel_auth_method": "key", "tunnel_private_key": "SECRETTEXT"})
    assert "SECRETTEXT" not in str(found.value)


def test_mongodb_options_are_used():
    options = {"auth_source": "users", "replica_set": "rs0", "extra_hosts": "b:2", "read_preference": "nearest", "uri_params": "appName=x"}
    assert _uri(options, "a", 1, "d", "u@", "p/") == "mongodb://u%40:p%2F@a:1,b:2/d?authSource=users&replicaSet=rs0&readPreference=nearest&appName=x"
    assert _uri({}, "a", 1, "d", "", "") == "mongodb://a:1/d"


def test_a_source_this_worker_cannot_tunnel_is_refused():
    from cdc_worker.worker import Worker

    with pytest.raises(ValueError, match="CAPTURE_FIRST_LOAD"):
        Worker._build_connector(object(), {"connector_type": "postgres", "ssh_config": {"tunnel_host": "bastion"}})
