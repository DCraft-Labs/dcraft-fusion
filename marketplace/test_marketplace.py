"""python -m pytest marketplace    Needs helm. docker, trivy and kubectl are stand-ins: nothing is sent."""
import json
import os
import re
import shutil
import subprocess
import tarfile
from pathlib import Path

import pytest
import yaml

import build
import chart
import check
import clouds

HERE = Path(__file__).resolve().parent
LISTING = HERE / "listing.example.yaml"
CANARY = "canary-5d1f"


@pytest.fixture(scope="module", params=["aws", "azure", "google"])
def made(request, tmp_path_factory):
    return request.param, build.build(request.param, LISTING, tmp_path_factory.mktemp("m") / request.param, "2.0.0")


def test_every_image_of_the_chart_is_in_the_package(made):
    cloud, out = made
    pairs = [line.split() for line in (out / "images.txt").read_text().splitlines()]
    in_chart = {i.source for i in chart.images(yaml.safe_load((chart.CHART / "values.yaml").read_text()))}
    assert {s for s, _ in pairs} - {clouds.TEST_DATABASE} == in_chart and len(in_chart) == 14
    assert len({t for _, t in pairs}) == len(pairs) and all(t.endswith(":2.0.0") for _, t in pairs)
    # What the started pods name is what push.sh copies, no more and no less invented.
    folder = next(out.rglob("Chart.yaml")).parent
    text = check.helm("template", "dcraft", str(folder), "-f", str(check.EVERYTHING), "--set", "nessie.backend.jdbc.existingSecret=x,committer.enabled=false")
    used = set(re.findall(r'image: "?([^"\s]+)', text)) | set(re.findall(r'value: "(\S+transform-worker:\S+)"', text))
    assert len(used) >= 12 and used <= {t for _, t in pairs}


def test_no_password_can_go_through_the_chart(made):
    _, out = made
    folder = next(out.rglob("Chart.yaml")).parent
    given = ["--set", f"redis.password={CANARY},global.databaseUrl=postgresql://u:{CANARY}@h/d,controlPlane.secrets.jwtSecretKey={CANARY}"]
    assert CANARY not in check.helm("template", "dcraft", str(folder), *given)
    with pytest.raises(RuntimeError, match="existingSecret is required"):
        check.helm("template", "dcraft", str(folder), "--set", "nessie.backend.type=JDBC")


def test_azure_files_fit_together(made):
    cloud, out = made
    if cloud != "azure":
        pytest.skip("only for Azure")
    template, form = (json.loads((out / n).read_text()) for n in ("mainTemplate.json", "createUIDefinition.json"))
    assert set(form["parameters"]["outputs"]) == set(template["parameters"])  # otherwise the portal refuses the form
    settings = template["resources"][0]["properties"]["configurationSettings"]
    assert {re.fullmatch(r"\[parameters\('(.+)'\)\]", v)[1] for v in settings.values()} <= set(template["parameters"])
    values = yaml.safe_load((out / "fusion-cdc" / "values.yaml").read_text())
    for name in settings:
        node = values
        for part in name.split("."):
            assert part in node, f"{name} is no setting of the chart"
            node = node[part]
    # Microsoft changes only global.azure.images. Everything has to follow it.
    keys = values["global"]["azure"]["images"]
    moved = ",".join(f"global.azure.images.{k}.registry=other.azurecr.io" for k in keys)
    text = check.helm("template", "dcraft", str(out / "fusion-cdc"), "-f", str(check.EVERYTHING), "--set",
                      f"{moved},nessie.backend.jdbc.existingSecret=x,committer.enabled=false")
    assert "dcraftmarketplace.azurecr.io" not in text and text.count("other.azurecr.io/") >= 14


def test_google_schema_names_settings_of_the_chart_and_its_rights(made):
    cloud, out = made
    if cloud != "google":
        pytest.skip("only for Google")
    schema = yaml.safe_load((out / "schema.yaml").read_text())
    values = yaml.safe_load((out / "chart" / "fusion-cdc" / "values.yaml").read_text())
    names = [n for i in schema["x-google-marketplace"]["images"].values() for n in i["properties"]]
    names += [n for n in schema["properties"] if "." in n]
    for name in names:
        node = values
        for part in name.split("."):
            assert part in node, f"{name} is no setting of the chart"
            node = node[part]
    ours = [d for d in yaml.safe_load_all(check.helm("template", "x", str(chart.CHART), "-f", str(check.EVERYTHING))) if d and d["kind"] == "Role"]
    asked = schema["properties"]["controlPlane.serviceAccount"]["x-google-marketplace"]["serviceAccount"]["roles"]
    assert [r["rules"] for r in ours] == [asked[0]["rules"]]
    # Google lays the test files over the chart and renders both together.
    whole = out.parent / "tested"
    shutil.copytree(out / "chart" / "fusion-cdc", whole / "chart")
    with tarfile.open(out / "data-test" / "chart" / "chart.tar.gz") as tar:
        tar.extractall(whole, filter="data")
    docs = [d for d in yaml.safe_load_all(check.helm("template", "dcraft", str(whole / "chart"))) if d]
    secret = next(d for d in docs if d["kind"] == "Secret")
    needed = {e["valueFrom"]["secretKeyRef"]["key"] for d in docs if d["kind"] in ("Deployment", "StatefulSet")
              for c in d["spec"]["template"]["spec"]["containers"] for e in c.get("env") or []
              if "secretKeyRef" in e.get("valueFrom", {}) and not e["valueFrom"]["secretKeyRef"].get("optional")
              and e["valueFrom"]["secretKeyRef"]["name"] == secret["metadata"]["name"]}
    assert needed and needed <= set(secret["stringData"])
    assert "test-database" not in check.helm("template", "dcraft", str(out / "chart" / "fusion-cdc"))


def test_the_check_finds_what_a_marketplace_refuses(tmp_path):
    copy = chart.Copy(tmp_path / "c")
    wrong = "\n".join(check.package("google", copy.folder, copy.images, "us-docker.pkg.dev/a/b/c"))
    for part in ("asks for a password in redis.password", "still names redis:7.2-alpine", "goog-partner-solution is missing"):
        assert part in wrong or "helm" in wrong and part != "goog-partner-solution is missing", wrong


@pytest.mark.parametrize("change,says", [
    (("values.yaml", "repository: redis", "repository:  redis"), "values.yaml has changed around repository redis"),
    (("templates/redis.yaml", "key: password", "key: pass"), "templates/redis.yaml of the chart has changed"),
    (("values.yaml", '  password: ""  ', '  password: "x"  '), "password in redis.password"),
])
def test_a_changed_chart_stops_the_package_and_leaves_nothing(tmp_path, monkeypatch, change, says):
    ours = tmp_path / "ours"
    shutil.copytree(chart.CHART, ours)
    name, old, new = change
    text = (ours / name).read_text()
    assert old in text
    (ours / name).write_text(text.replace(old, new))
    monkeypatch.setattr(build, "Copy", lambda folder: chart.Copy(folder, ours))
    with pytest.raises(chart.PackageError, match=re.escape(says)):
        build.build("aws", LISTING, tmp_path / "out", "2.0.0")
    assert not (tmp_path / "out").exists()


@pytest.mark.parametrize("cloud,key,value", [
    ("aws", "registry", "docker.io/me"), ("aws", "registry", None), ("azure", "registry", "a.azurecr.io/x"), ("azure", "registry", "ghcr.io"),
    ("google", "registry", "a/b; rm x"), ("google", "service_name", "$(id)"), ("google", "partner_name", "x'y"),
])
def test_names_from_the_portal_are_checked(tmp_path, cloud, key, value):
    whole = yaml.safe_load(LISTING.read_text())
    whole[cloud][key] = value
    (tmp_path / "l.yaml").write_text(yaml.safe_dump(whole))
    with pytest.raises(chart.PackageError, match=f"{cloud}.{key}"):
        build.build(cloud, tmp_path / "l.yaml", tmp_path / "out", "2.0.0")


def test_versions(tmp_path):
    with pytest.raises(chart.PackageError, match="Azure takes only"):
        build.build("azure", LISTING, tmp_path / "a", "2.0.0-alpha.2")
    with pytest.raises(chart.PackageError, match="not a version"):
        build.build("aws", LISTING, tmp_path / "b", "latest")
    tmp_path.joinpath("c").mkdir()
    with pytest.raises(chart.PackageError, match="there already"):
        build.build("aws", LISTING, tmp_path / "c", "2.0.0")


def stand_in(folder, name, body):
    folder.mkdir(exist_ok=True)
    (folder / name).write_text(f'#!/bin/bash\necho "{name} $*" >> "$LOG"\n{body}\n')
    (folder / name).chmod(0o755)


def run(script, *args, tmp_path, **env):
    (tmp_path / "log").touch()
    done = subprocess.run([str(HERE / script), *map(str, args)], capture_output=True, text=True, timeout=60, stdin=subprocess.DEVNULL,
                          env={"PATH": f"{tmp_path / 'bin'}:{os.environ['PATH']}", "LOG": str(tmp_path / "log"), **env})
    return done.returncode, done.stdout + done.stderr, (tmp_path / "log").read_text()


DOCKER = f'''case "$3" in inspect) printf 'Name: x\\nDigest:    sha256:{"a" * 64}\\n';; *) case "$*" in *" -") echo "  $(cat)" >> "$LOG";; esac;; esac'''


@pytest.mark.parametrize("found,code", [(3, 1), (1, 1), (0, 0)])
def test_nothing_is_copied_before_every_image_was_looked_at(made, tmp_path, found, code):
    cloud, out = made
    stand_in(tmp_path / "bin", "docker", DOCKER)
    stand_in(tmp_path / "bin", "helm", "")
    stand_in(tmp_path / "bin", "trivy", f'case "$*" in *trino*) exit {found};; esac')
    got, said, log = run("push.sh", out, "push", tmp_path=tmp_path)
    assert got == code, said
    copied = [line for line in log.splitlines() if re.search("imagetools create|buildx build|helm push", line)]
    if code:
        assert not copied and "trino" in said
        return
    n = len((out / "images.txt").read_text().splitlines())
    assert len(copied) == n + {"aws": 1, "azure": 0, "google": 1}[cloud]
    assert "Nothing was submitted" in said and f"redis@sha256:{'a' * 64}" in log and "7.2-alpine@" not in log
    # What was looked at is what is copied.
    assert set(re.findall(r"trivy .* (\S+@\S+)$", log, re.M)) == set(re.findall(r"(?:FROM |create --tag \S+ )(\S+@\S+)$", log, re.M))
    if cloud == "google":
        assert all("manifest:com.googleapis.cloudmarketplace.product.service.name=services/" in c and ":2.0 " in c for c in copied)


def test_scan_copies_nothing(made, tmp_path):
    stand_in(tmp_path / "bin", "docker", DOCKER)
    stand_in(tmp_path / "bin", "trivy", "")
    code, said, log = run("push.sh", made[1], "scan", tmp_path=tmp_path)
    assert code == 0 and not re.search("imagetools create|buildx build|helm push", log), said


def test_the_secret_holds_what_the_chart_reads(tmp_path):
    stand_in(tmp_path / "bin", "kubectl", '[ "$2" = secret ] && [ "$1" = create ] && cat > "$LOG.secret"; exit 0')
    code, said, log = run("secret.sh", "dcraft", "dcraft", tmp_path=tmp_path, DATABASE_URL=f"postgresql://u:{CANARY}@db:5432/d")
    assert code == 0, said
    kept = dict(line.split("=", 1) for line in (tmp_path / "log.secret").read_text().splitlines())
    assert CANARY not in said + log and kept["REDIS_PASSWORD"] not in said + log and kept["ADMIN_PASSWORD"] not in said + log
    assert f":{kept['REDIS_PASSWORD']}@dcraft-redis-master.dcraft.svc" in kept["REDIS_URL"] and len(set(kept.values())) == len(kept)
    text = check.helm("template", "dcraft", str(chart.CHART), "-n", "dcraft", "-f", str(check.EVERYTHING), "--set",
                      "gateways.sql.enabled=false,gateways.ai.enabled=false,gateways.models.enabled=false,gateways.search.enabled=false")
    assert {"DATABASE_URL", "REDIS_URL", "POLICYD_TOKEN"} <= set(kept) and set(re.findall(r"key: ([A-Z_]+)$", text, re.M)) - set(kept) <= {
        "S3_ENDPOINT", "S3_ACCESS_KEY", "S3_SECRET_KEY", "ICEBERG_CATALOG_CONFIG", "SMTP_PASSWORD"}  # the last one may be missing


@pytest.mark.parametrize("kubectl,env,says", [
    ("[ \"$2\" = secret ] && echo secret/x; exit 0", {}, "was not changed"),
    ("[ \"$2\" = namespace ] && exit 1; exit 0", {}, "Make the namespace first"),
    ("exit 0", {"DATABASE_URL": f"mysql://{CANARY}"}, "must start with postgresql://"),
])
def test_the_secret_is_never_replaced(tmp_path, kubectl, env, says):
    stand_in(tmp_path / "bin", "kubectl", kubectl)
    code, said, log = run("secret.sh", "dcraft", "dcraft", tmp_path=tmp_path, **{"DATABASE_URL": "postgresql://u@h/d", **env})
    assert code == 1 and says in said and CANARY not in said and "create" not in log
