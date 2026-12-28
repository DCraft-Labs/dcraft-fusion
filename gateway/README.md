# Gateways

Configuration for the two gateways we adopt, not their code. `queryflux/` handles SQL and `agentgateway/` handles AI tools. Both ask `policyd` before anything runs.

## Start both

Set the variables from [queryflux](queryflux/README.md) and [agentgateway](agentgateway/README.md) in `gateway/.env` or the shell. `POLICYD_URL` and `QUERYFLUX_URL` are ignored here: on the shared network the services find each other by name.

```bash
docker compose -f gateway/compose.yaml up --build -d
```

- QueryFlux (8080) and agentgateway (3000) are published on `127.0.0.1` only. Put a TLS proxy in front.
- Trino and DuckDB are on a second network that only QueryFlux joins, so no tool server can go around it.
- `OIDC_AUDIENCE` must be the same for both, because an agent's token passes through to QueryFlux.
- Each folder also starts by itself. Then set the address of the missing service.
