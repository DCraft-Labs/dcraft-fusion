"""Pod logs hold what every customer's work wrote: only an administrator of the installation reads them."""
from ..api_fixtures import *  # noqa: F401,F403


def test_only_a_superuser_reads_pod_logs(client, make_user, admin_headers):
    assert client.get("/api/v1/monitoring/logs/some-pod", headers=admin_headers).status_code == 403
    answer = client.get("/api/v1/monitoring/logs/some-pod", headers=make_user((), superuser=True))
    assert answer.status_code == 200 and answer.json()["lines"] == []
