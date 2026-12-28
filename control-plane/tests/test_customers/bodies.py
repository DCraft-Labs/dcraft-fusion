"""What ``everything.Caller`` cannot make up by itself."""

# Routes that everybody may call, and why.
OPEN = {
    "GET /": "says the name of the service",
    "GET /docs": "leads to the description of the API",
    "GET /openapi.json": "leads to the description of the API",
    "GET /health": "for the computer that starts the service",
    "GET /health/ready": "for the computer that starts the service",
    "GET /health/live": "for the computer that starts the service",
    "GET /metrics": "for the monitoring server; no figures of customers",
    "GET /api/v1/monitoring/health": "for the container; says only whether it works to people who did not sign in",
    "POST /api/v1/auth/login": "before the sign-in",
    "POST /api/v1/auth/refresh": "asks for the refresh token",
    "POST /api/v1/auth/register": "asks for a superuser, unless ALLOW_PUBLIC_REGISTRATION is on",
    "POST /api/v1/public/erasures": "asks for the token of an intake",
    "GET /api/v1/public/erasures/{request_id}": "asks for the token of an intake",
    "GET /api/v1/public/ledger-check.py": "a program for auditors",
    "GET /api/v1/public/signing-keys": "public keys",
    "POST /api/v1/public/certificates/check": "checks a certificate that the caller has",
    "POST /api/v1/public/erasure-answers/{answer_id}": "asks for the signature of the system that was told to erase",
    "POST /api/v1/public/keys/read": "asks for the token of an approved reader",
    "POST /api/v1/public/keys/hash": "asks for the token of an approved reader",
}

# Added to what is made up from the model of the body.
COST_RULE = {"module": "cost", "name": "limit", "rule": {"max_usd_per_query": 1}, "scope": {}, "mode": "watch"}
BODIES = {
    "POST /api/v1/access/check": {"table_ref": "canary_ns.canary_table"},
    "POST /api/v1/access/tokens/open": {"values": ["tk1.AAAA"], "reason": "asked by letter"},
    "POST /api/v1/access/tools/{pin_id}/decision": {"seen_hash": "0" * 64},
    "POST /api/v1/alerts/channels": {"config": {"recipients": ["somebody@example.com"]}},
    "POST /api/v1/alerts/rules": {"scope_type": "connection", "source_id": None, "destination_id": None},
    "POST /api/v1/alerts/rules/test": {"scope_type": "connection", "source_id": None, "destination_id": None},
    "POST /api/v1/alerts/suppressions": {"start_time": "2030-01-01T00:00:00Z", "end_time": "2030-01-02T00:00:00Z"},
    "POST /api/v1/auth/change-password": {"new_password": "Another-pass-1"},
    "POST /api/v1/connections/{connection_id}/admission-confirm": {"mode": "normal"},
    "POST /api/v1/cost/bills": {"cloud": "azure", "secret": "sp=rl&sig=canary", "config": {
        "container": "https://account.blob.core.windows.net/bills", "export": "transfer"}},
    "POST /api/v1/dlq/{connection_id}/changes/discard": {"id": "1-1"},
    "POST /api/v1/dlq/{connection_id}/changes/replay": {"id": "1-1"},
    "POST /api/v1/platform/policies": COST_RULE,
    "PUT /api/v1/platform/policies/{policy_id}": COST_RULE,
    "POST /api/v1/privacy/erasures": {"person": "a.person@example.com", "reason": "asked by letter"},
    "POST /api/v1/sources/{source_id}/cdc-config": {"replication_method": "binlog"},
}

# Routes that reach another computer without looking at anybody's rows.
DIALS = {
    "POST /api/v1/capture/ssh-host-key": "asks the host that the caller names for its key",
    "PUT /api/v1/privacy/ledger-copy": "tries the storage that the caller names",
    "POST /api/v1/cost/estimate": "asks the policy service about the caller's own text, for the caller's customer",
    "POST /api/v1/access/check": "asks the policy service about the caller's own rights",
}
