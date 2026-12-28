import pytest
from pymongo.uri_parser import parse_uri

from app.config import settings
from app.services.platform import capture_tunnel, mongo_options


def test_every_option_reaches_the_driver():
    config = {"auth_source": "users", "replica_set": "rs0", "extra_hosts": "b:27018, c", "read_preference": "secondaryPreferred",
              "extra_uri_params": "?maxStalenessSeconds=120&appName=copy", "sample_size": 100}
    assert mongo_options.why_not(config, False) is None
    found = parse_uri(mongo_options.uri("a", 27017, "shop", "u@x", "p:/%40", config))
    assert found["nodelist"] == [("a", 27017), ("b", 27018), ("c", 27017)]
    assert (found["username"], found["password"], found["database"]) == ("u@x", "p:/%40", "shop")
    assert {k.lower(): v for k, v in found["options"].items()} == {
        "authsource": "users", "replicaset": "rs0", "readpreference": "secondaryPreferred", "maxstalenessseconds": 120, "appname": "copy"}


def test_behind_a_tunnel_only_that_server_is_used():
    uri = mongo_options.uri("127.0.0.1", 40000, "shop", "u", "p", {"replica_set": "rs0"}, through_tunnel=True)
    assert "directConnection=true" in uri and "127.0.0.1:40000/shop" in uri
    assert "more members" in mongo_options.why_not({"extra_hosts": "b:1"}, True)
    assert "Leave it out" in mongo_options.why_not({"extra_uri_params": "directConnection=true"}, True)


@pytest.mark.parametrize("config, reason", [
    ({"extra_uri_params": "socketTimeoutMS=30000"}, "cannot use the URI parameter socketTimeoutMS"),
    ({"extra_uri_params": "authSource=x"}, "field of its own: Auth source"),
    ({"extra_uri_params": "tls=true"}, "SSL / TLS"),
    ({"extra_uri_params": "nonsense"}, "name=value"),
    ({"extra_uri_params": "appName=a/b"}, "name=value"),
    ({"read_preference": "fastest"}, "Read preference"),
    ({"extra_hosts": "b:1/evil"}, "not a member"),
    ({"extra_hosts": "b:1", "extra_uri_params": "directConnection=true"}, "one server"),
    ({"extra_uri_params": "maxStalenessSeconds=120"}, "other than primary"),
])
def test_what_capture_cannot_use_is_refused(config, reason):
    assert reason in mongo_options.why_not(config, False)


def test_a_parameter_from_before_the_check_does_not_stop_a_running_source():
    assert mongo_options.for_worker({"extra_uri_params": "socketTimeoutMS=1&appName=x"})["uri_params"] == "appName=x"
    assert mongo_options.for_worker(None) == {"auth_source": "admin", "replica_set": "", "extra_hosts": "", "read_preference": "", "uri_params": ""}


def test_the_files_of_a_certificate_are_removed_again():
    files: list = []
    options = mongo_options._tls({"ssl_mode": "verify-ca", "ssl_ca": "CA", "ssl_cert": "CERT", "ssl_key": "KEY"}, files)
    assert options["tlsAllowInvalidCertificates"] is False and open(options["tlsCertificateKeyFile"]).read() == "CERT\nKEY"
    with mongo_options.client("127.0.0.1", 1, "d", None, None, {}, ssl_enabled=True, ssl_config={"ssl_mode": "require"}) as client:
        assert client is not None
    assert mongo_options._tls({"ssl_mode": "disable"}, []) == {}
    import os
    for path in files:
        assert oct(os.stat(path).st_mode & 0o777) == "0o600"
        os.unlink(path)


def test_options_that_the_other_loader_ignores_are_refused(monkeypatch):
    config = {"auth_source": "users", "replica_set": "rs0", "read_preference": "nearest"}
    monkeypatch.setattr(settings, "CAPTURE_FIRST_LOAD", "mysql")
    assert "read preference" in capture_tunnel.not_honoured("mongodb", config)
    assert capture_tunnel.not_honoured("mongodb", {"auth_source": "users", "replica_set": "rs0", "sample_size": 5}) is None
    assert capture_tunnel.not_honoured("postgres", config) is None
    monkeypatch.setattr(settings, "CAPTURE_FIRST_LOAD", "mongodb")
    assert capture_tunnel.not_honoured("mongodb", config) is None
