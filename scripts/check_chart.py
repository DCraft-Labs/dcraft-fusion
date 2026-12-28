#!/usr/bin/env python3
"""Does the chart give every program what its code reads, and nothing it does not read?

    helm template r helm/fusion-cdc -f helm/ci-values.yaml | python3 scripts/check_chart.py --everything docker/compose.yaml

"Missing" settings are only looked for with --everything, on a rendering with every feature on.

Also: every pod has requests, limits, no root and a network rule, every rule names pods that exist,
and no password is written into a manifest. The SQL gateway keeps its guards. Needs PyYAML.
"""
import glob
import re
import sys

import yaml

SKIP = re.compile(r"_test\.go$|/tests?/|/target/|/live_|copytest")


def sources(*patterns):
    return [f for p in patterns for f in glob.glob(p, recursive=True) if not SKIP.search(f)]


def go_command(name):
    seen, todo, files = set(), [f"platform-go/cmd/{name}"], []
    while todo:
        folder = todo.pop()
        if folder in seen:
            continue
        seen.add(folder)
        for f in sources(folder + "/*.go"):
            files.append(f)
            todo += ["platform-go/" + m for m in re.findall(r'"dcraft/platform/([^"]+)"', open(f).read())]
    return files


# Program -> its source files. The key is also the chart's component and the compose service.
PROGRAMS = {
    "control-plane": sources("control-plane/app/**/*.py", "migrations/**/*.py"),
    "capture-worker": sources("cdc-worker-rust/src/**/*.rs", "cdc-worker-rust/tunnel/*.go", "cdc-worker-rust/tunnel/netguard/*.go"),
    "lake-sink": sources("cdc-sink-go/*.go", "cdc-sink-go/netguard/*.go"),
    "transform-worker": sources("transform-worker/*.py"),
    "iceberg-committer": sources("transform-worker/*.py"),
    "cdc-worker": sources("cdc-workers/**/*.py"),
    "lake-mcp": sources("gateway/agentgateway/lake-mcp/*.go"),
    "connect": go_command("connect"), "lakeops": go_command("lakeops"),
    "policyd": go_command("policyd"), "shortcuts": go_command("shortcuts"), "search": go_command("search"),
}
# How a setting is read. Helpers of our own are named env..., number or duration.
READ = re.compile(r"""(?:Getenv|getenv|LookupEnv|environ\.get|env::var|\b[a-z_]*[eE]nv[A-Za-z_]*|number|duration)\s*[(\[]\s*["']([A-Z][A-Z0-9_]{2,})["']|environ\[["']([A-Z][A-Z0-9_]+)""")
# Read in a way the line above cannot see (the name is passed on, or built from parts).
INDIRECT = {
    "capture-worker": "MONGO_SNAPSHOT MYSQL_SNAPSHOT POSTGRES_SNAPSHOT MYSQL_SNAPSHOT_THREADS MYSQL_SNAPSHOT_MAX_STREAM_TASKS POSTGRES_SNAPSHOT_THREADS POSTGRES_SNAPSHOT_MAX_STREAM_TASKS LAKE_STREAM_PREFIX LAKE_ACTIVE_SET",
    "lake-sink": "S3_ENDPOINT S3_REGION S3_ACCESS_KEY S3_SECRET_KEY",
    "lakeops": "S3_ENDPOINT S3_REGION S3_ACCESS_KEY S3_SECRET_KEY", "connect": "S3_ENDPOINT S3_REGION S3_ACCESS_KEY S3_SECRET_KEY",
    "policyd": "AGENTGATEWAY_TLS_CERT AGENTGATEWAY_TLS_KEY POLICYD_TLS_CERT POLICYD_TLS_KEY POLICY_REFRESH POLICY_MAX_AGE",
    "search": "POLICY_REFRESH POLICY_MAX_AGE",
}
# Read by a library or the language, not by our own lines.
LIBRARY = re.compile(r"^(AWS_|AZURE_|GOOGLE_|KUBERNETES_SERVICE_HOST$|GOMEMLIMIT$|HOME$|TZ$|RUST_LOG$|SSL_CERT_FILE$)")
# Settings with a default that the chart leaves alone. A new setting fails here until somebody decides.
OPTIONAL = {
    "control-plane": r"ADMISSION_|COMMITTER_|TRANSFORM_SCALER_|CDC_WORKER_|INITIAL_LOAD_|CDC_BASELINE_|CONTROL_PLANE_RESERVED_|DEFAULT_CDC_|SCHEDULER_|SLOT_|KEYCLOAK_|SMTP_|POSTGRES_|KUBERNETES_|WORKER_(CONTROL|DEPLOYMENT|NAMESPACE)|(ALLOW_PUBLIC_REGISTRATION|APP_PORT|AUTO_BULK_MODE_ROW_THRESHOLD|JWT_ALGORITHM|K8S_NAMESPACE|POD_NAME|RUST_MONGO_WORKER_ENABLED|TENANT_NAMESPACE_PREFIX|SCHEMA_REINTROSPECT_INTERVAL_HOURS|REDIS_PASSWORD|ADMIN_EMAIL)$",
    "capture-worker": r"MONGO_OPLOG_|MONGO_READER_|MONGO_SNAPSHOT_(BATCH|MIN)|SOURCE_|TRANSFORM_BRIDGE_|(BRIDGE_EVENTS_PER_TASK|CDC_HEARTBEAT_S|CDC_RELOAD_SOURCES|CDC_START_AT_END|CHECKPOINT_DB_PATH|CHECKPOINT_SYNC_INTERVAL|DRY_RUN|FALLBACK_DB_PATH|FALLBACK_DRAIN_INTERVAL|HEARTBEAT_INTERVAL|LOG_LEVEL|MAX_CONCURRENT_TABLES|MAX_STREAM_TASKS|OPLOG_PROFILE|REDIS_PASSWORD|REDIS_STREAM_MAXLEN|SSH_TUNNEL_PROGRAM|THREADS)$",
    "lake-sink": r"SINK_(CPUPROFILE|HEAPPROF|GOGC|GROUP|MAX_WAIT_MS|MEM_LIMIT_MB|SUPPRESSION|TABLE_PROPS|VECTOR_KEYS)|GOGC$",
    "transform-worker": r"CDC_(BATCH|CONNECTION|CONN|CONSUMER|PURE|STREAM)|COMMITTER_|ICEBERG_|INITIAL_LOAD_|(AWS_ROLE_ARN|DEAD_LETTER_QUEUE|ENCRYPTION_KEY|FUSION_EXPRESSION_ALLOWLIST|HIGH_PRIORITY_QUEUE|IN_FLIGHT_QUEUE|LOG_LEVEL|MAX_TASK_RETRIES|METADATA_DB_DSN|MONGO_SCHEMA_SAMPLE_SIZE|POSTGRES_FAST_FROM_BYTES|POSTGRES_PREPARE_PROCESSES|SOURCE_SCHEMA_CACHE_TTL_S|TRANSFORM_WORKER_PROMETHEUS_PORT)$",
    "iceberg-committer": r".",
    "cdc-worker": r".",  # the older workers: only what is given is checked
    "lake-mcp": r"LAKE_MCP_ADDR$",
    "connect": r"(CONNECT_LISTEN|CONNECT_IDENTITY_FILES|LAKE_LOCATION|CONNECT_WEBHOOK_LISTEN|CONNECT_STREAM_PREFIX|CONNECT_ACTIVE_SET|LAKE_STREAM_PREFIX|LAKE_ACTIVE_SET|STREAM_PREFIX|ACTIVE_SET|PROOF_TIME_LIMIT|SINK_S3_COMPAT|S3_)",
    "lakeops": r"S3_|LAKEOPS_LISTEN$|CONNECT_IDENTITY_FILES|(CONNECT_|LAKE_)?(STREAM_PREFIX|ACTIVE_SET)$",
    "policyd": r"(AGENTGATEWAY_ADDR|POLICYD_TLS_|AGENTGATEWAY_TLS_|POLICY_REFRESH|POLICY_MAX_AGE)",
    "search": r"(SEARCH_LISTEN|PERSON_HASH_KEY|POLICY_REFRESH|POLICY_MAX_AGE|.*STREAM_PREFIX|.*ACTIVE_SET|BANK_ID|OIDC_)",
}


def reads(program):
    text = "".join(open(f).read() for f in PROGRAMS[program])
    names = {m[1] or m[2] for m in READ.finditer(text)} | set(INDIRECT.get(program, "").split())
    if program == "cdc-worker":  # settings are fields of a pydantic class
        names |= set(re.findall(r"^    ([A-Z][A-Z0-9_]+):", open("cdc-workers/cdc_worker/config.py").read(), re.M))
    if program == "control-plane":
        names |= set(re.findall(r"^    ([A-Z][A-Z0-9_]+):", open("control-plane/app/config.py").read(), re.M))
    return names, text


def pods(docs):
    """(name, component, labels, pod spec) of everything that runs."""
    for d in docs:
        if d.get("kind") in ("Deployment", "StatefulSet"):
            template = d["spec"]["template"]
            labels = template["metadata"]["labels"]
            yield d["metadata"]["name"], labels.get("app.kubernetes.io/component", ""), labels, template["spec"]


def refused(docs, every, rules):
    """Addresses that a pod is configured with, and that the network rules would not let it reach."""
    services = {d["metadata"]["name"]: d for d in docs if d.get("kind") == "Service"}
    maps = {d["metadata"]["name"]: d.get("data", {}) for d in docs if d.get("kind") == "ConfigMap"}
    matches = lambda labels, selector: all(labels.get(k) == v for k, v in selector.items())
    for name, _, labels, spec in every:
        env = {e["name"]: str(e.get("value", "")) for c in spec["containers"] for e in c.get("env", [])}
        texts = list(env.values())
        for volume in spec.get("volumes", []):
            texts += maps.get(volume.get("configMap", {}).get("name"), {}).values()
        wanted = set()
        for text in texts:
            wanted |= set(re.findall(r"\b([a-z0-9-]+)(?:\.[a-z0-9-]+\.svc\.cluster\.local)?:(\d{2,5})\b", text))
        if "REDIS_URL" in env:  # its value is in a secret
            wanted |= {(s, "6379") for s in services if s.endswith("-redis-master")}
        for service, port in wanted:
            if service not in services:
                continue
            spec_ = services[service]["spec"]
            entry = next((p for p in spec_["ports"] if str(p["port"]) == port), None)
            if entry is None:
                yield f"{name}: {service} has no port {port}"
                continue
            for target, _, to_labels, to_spec in every:
                if not matches(to_labels, spec_["selector"]):
                    continue
                target_port = entry.get("targetPort", entry["port"])
                number = next((p["containerPort"] for c in to_spec["containers"] for p in c.get("ports", [])
                               if p.get("name") == target_port), target_port)
                selected = [r for r in rules if matches(to_labels, r["spec"]["podSelector"]["matchLabels"])]
                allowed = any(
                    (not part.get("ports") or number in [p["port"] for p in part["ports"]])
                    and (not part.get("from") or any(
                        "namespaceSelector" in peer or matches(labels, peer.get("podSelector", {}).get("matchLabels", {"x": "y"}))
                        for peer in part["from"]))
                    for r in selected for part in r["spec"].get("ingress", []))
                if selected and not allowed:
                    yield f"{name}: its address {service}:{port} is closed to it by a network rule"


def sql_gateway(docs):
    """The SQL gateway has the same files in the chart and in gateway/, keeps its guards, and gives
    DuckDB no secret that a query could read with getenv()."""
    maps = {d["metadata"]["name"]: d["data"] for d in docs if d.get("kind") == "ConfigMap"}
    own = "gateway/queryflux/"
    for name, data in maps.items():
        for key, path in (("tables_only.py", "guards/tables_only.py"), ("by_region.py", "guards/by_region.py"), ("render.py", "render.py"), ("snowflake.yaml", "snowflake.yaml"), ("same_on_duckdb.py", "same_on_duckdb.py"), ("init.sql", "duckdb/init.sql")):
            if key in data and data[key].strip() != open(own + path).read().strip():
                yield f"{name}: {key} is not the same as {own}{path}"
    configs = [data["config.yaml"] for name, data in maps.items() if name.endswith("-queryflux")]
    for where, text in [("chart", t) for t in configs] + [("compose", open(own + "config.yaml").read())]:
        config = yaml.safe_load(text)
        if config["queryflux"].get("configReloadIntervalSecs") != 0:
            yield f"QueryFlux ({where}): without configReloadIntervalSecs: 0 it drops its guardrails after 30 seconds"
        if [k for k in ("clusters", "groups", "router") if f"# regions: {k}" not in text]:
            yield f"QueryFlux ({where}): the lines that render.py replaces for SQL_REGIONS are missing"
        kinds = [g.get("name") or g["kind"] for g in config["guardrails"]["global"]]
        if not {"read_only", "python_script"} <= set(kinds):
            yield f"QueryFlux ({where}): a guardrail is missing"
    given = {"compose": yaml.safe_load(open(own + "compose.yaml"))["services"]["duckdb"].get("environment", {})}
    for name, component, _, spec in pods(docs):
        if component == "duckdb":
            given[name] = [e["name"] for c in spec["containers"] for e in c.get("env", [])]
    for where, names in given.items():
        for secret in sorted(n for n in names if re.search(r"PASSWORD|SECRET|TOKEN|KEY", n)):
            yield f"DuckDB ({where}): {secret} is in its environment, where every query could read it"


def internal_routes(docs):
    """/api/v1/internal hands out passwords to the workers. Nothing that faces outside may pass it on."""
    blocked = re.compile(r"location /api/v1/internal \{[^}]*return 404;")
    texts = {d["metadata"]["name"]: d["data"]["default.conf"] for d in docs if d.get("kind") == "ConfigMap" and "default.conf" in d["data"]}
    texts["docker/Dockerfile.frontend"] = open("docker/Dockerfile.frontend").read()
    for where, text in texts.items():
        if "location /api/ " in text and not blocked.search(text):
            yield f"{where}: nginx passes /api/v1/internal on"
    for d in docs:
        for rule in d["spec"]["rules"] if d.get("kind") == "Ingress" else []:
            to = {p["path"]: p["backend"]["service"]["name"] for p in rule["http"]["paths"]}
            control = {p for p, service in to.items() if service.endswith("control-plane-svc")}
            if control and to.get("/api/v1/internal", "control-plane-svc").endswith("control-plane-svc"):
                yield f"{d['metadata']['name']}: the ingress passes /api/v1/internal on"


def main(args):
    everything = "--everything" in args
    compose_files = [a for a in args if not a.startswith("--")]
    docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
    wrong, given = [], {}

    def program_of(component):
        return {"connect-read": "connect", "connect-write": "connect", "cdc-worker": "cdc-worker"}.get(component, component)

    for name, component, _, spec in pods(docs):
        for c in spec["containers"]:
            env = c.get("env", [])
            given.setdefault(program_of(component), set()).update(e["name"] for e in env)
            for e in env:
                if re.search(r"PASSWORD|SECRET|TOKEN|_KEY$", e["name"]) and e.get("value") and not e["value"].startswith("/"):
                    wrong.append(f"{name}: {e['name']} is written into the manifest")
    for path in compose_files:
        for service, s in yaml.safe_load(open(path))["services"].items():
            given.setdefault(program_of(service), set()).update(s.get("environment", {}))

    for program in sorted(set(given) & set(PROGRAMS)):
        names, text = reads(program)
        unread = sorted(n for n in given[program] if not LIBRARY.match(n) and n not in names and f'"{n}"' not in text and f"'{n}'" not in text)
        if unread:
            wrong.append(f"{program}: given but no code reads it: {' '.join(unread)}")
        missing = sorted(n for n in names - given[program] if not LIBRARY.match(n) and not re.match(OPTIONAL.get(program, "$^"), n))
        if everything and missing:
            wrong.append(f"{program}: the code reads it, nothing gives it: {' '.join(missing)}")

    every = list(pods(docs))
    rules = [d for d in docs if d.get("kind") == "NetworkPolicy"]
    matches = lambda labels, selector: all(labels.get(k) == v for k, v in selector.items())
    created_later = {"app.kubernetes.io/component": "iceberg-committer"}  # by the control plane
    for name, component, labels, spec in every:
        security = spec.get("securityContext") or {}
        if rules and not any(matches(labels, r["spec"]["podSelector"]["matchLabels"]) for r in rules):
            wrong.append(f"{name}: no network rule")
        for c in spec["containers"]:
            own = c.get("securityContext") or {}
            if not (own.get("runAsNonRoot") or security.get("runAsNonRoot")):
                wrong.append(f"{name}: may run as root")
            if own.get("allowPrivilegeEscalation", True):
                wrong.append(f"{name}: may gain privileges")
            res = c.get("resources") or {}
            if not (res.get("requests") and res.get("limits")):
                wrong.append(f"{name}: requests or limits missing")
    for r in rules:
        for part in r["spec"].get("ingress", []):
            for peer in part.get("from", []):
                selector = peer.get("podSelector", {}).get("matchLabels")
                if selector and "namespaceSelector" not in peer and selector != created_later:
                    component = selector.get("app.kubernetes.io/component")
                    if any(c == component for _, c, _, _ in every) and not any(matches(l, selector) for _, _, l, _ in every):
                        wrong.append(f"{r['metadata']['name']}: the rule for {component} selects no pod")

    wrong += sql_gateway(docs)
    wrong += internal_routes(docs)
    if rules:
        wrong += refused(docs, every, rules)

    print("\n".join(sorted(set(wrong))) or "chart and compose fit the code")
    return 1 if wrong else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
