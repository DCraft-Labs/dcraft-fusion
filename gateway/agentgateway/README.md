# AI tool gateway

[agentgateway](https://agentgateway.dev) 1.8.1 (Apache-2.0), pinned by digest in `compose.yaml`. AI agents connect here, never to a tool server.

```
agent --token--> agentgateway --every call and result--> policyd
                      |
                      +--same token--> lake-mcp --same token--> QueryFlux --> warehouse
                                                                   |
                                                                   +--> policyd
```

## Start

```bash
docker compose -f gateway/agentgateway/compose.yaml up --build
```

To start it together with QueryFlux, use `gateway/compose.yaml`.

| Variable | Meaning |
|---|---|
| `OIDC_ISSUER`, `OIDC_JWKS_URL` | The customer's sign-in service. The keys must load, or the gateway does not start |
| `OIDC_AUDIENCE` | The audience tokens must carry. QueryFlux must accept the same one, because it gets the same token |
| `MCP_PUBLIC_URL` | The address agents use, such as `https://ai.example.com/mcp` |
| `POLICYD_TOKEN` | Proves to `policyd` that the caller is a gateway |
| `LAKE_MCP_TOKEN` | Proves to `lake-mcp` that the caller is this gateway |
| `QUERYFLUX_URL` | QueryFlux's Trino address. Leave it out when both gateways start together with `gateway/compose.yaml` |
| `BANK_ID`, `CONTROL_PLANE_URL`, `WORKER_SHARED_SECRET` | For `policyd`, one per customer |

Put a TLS proxy in front of port 3000.

### Encryption to policyd

The calls to `policyd` carry its token, prompts and results, so encrypt them when it runs on another machine.

| On `policyd` | |
|---|---|
| `AGENTGATEWAY_TLS_CERT`, `AGENTGATEWAY_TLS_KEY` | TLS on port 8182, for `config.yaml` |
| `POLICYD_TLS_CERT`, `POLICYD_TLS_KEY` | A second port with TLS, `POLICYD_TLS_ADDR` (`:8443`), for `models.yaml`, QueryFlux and the control plane |
| `LISTEN_ADDR=127.0.0.1:8181` | Closes the port without TLS to other machines |

Renewed certificate files are used without a restart. In `config.yaml` and `models.yaml` change the port of each `host: policyd:...` and add this next to its `backendAuth`:

```yaml
backendTLS:
  root: /path/ca.pem # leave it out for a certificate of a public authority
  hostname: policyd
```

The control plane needs `POLICYD_URL=https://...:8443` and, for an authority of your own, `POLICYD_CA_FILE`.

## Who is calling

The gateway checks the token and sends `policyd` the claims from it. Request headers are not sent and not read.

| Token | Checked as |
|---|---|
| `act` claim present | That agent, acting for the person in `sub`. Both must be allowed |
| A person's token, fetched by a registered agent (`azp` or `client_id`) | The same |
| An agent's own token | The agent alone. Register it under the token's `sub` |
| An application nobody registered | Unknown. Refused as soon as a rule applies |

## Add a tool server

1. Add it under `mcp.targets`. Its `name` is the server name in policies: `name/tool`.
2. Make it reachable only from the gateway.
3. Add its name to `MCP_LAKE_SERVERS` only if every query it runs goes through QueryFlux with the caller's token. For all other servers `policyd` looks for table names in the arguments and for personal data in the result.
4. Do not use `backendAuth.passthrough` for a server you do not run. It would receive the caller's token.

## Language models

`models.yaml` puts the same program in front of the models that agents use. It is a container of its own, so the keys of the model providers are not where the tools are.

```
agent --token--> model-gateway --the whole request--> policyd
                      |        --every answer------->
                      +--provider key--> model
```

```bash
docker compose -f gateway/agentgateway/compose.yaml --profile models up --build
```

| Variable | Meaning |
|---|---|
| `MODEL_NAME` | The model's name, as clients ask for it |
| `MODEL_URL` | The provider's address in the OpenAI format, such as `https://api.openai.com/v1` |
| `MODEL_API_KEY` | The provider's key. Clients never see it |
| `MODEL_PORT` | The port on this machine, 3001 if left out |

Add more models under `llm.models` in the file.

In the console a model is the tool `model/<name>`, so an access rule can forbid it, or hide or refuse personal data. For data residency type its region as the engine `model:<name>`. Without a region, a residency rule that covers the model refuses requests with personal data.

What is checked:

- The whole request: messages, arguments and descriptions of tools, embeddings, all other fields. A rule that masks removes the values before the request leaves.
- Pictures, sound and files are refused where a rule hides or refuses personal data, because nobody can look into them. Kinds of requests that cannot be checked, such as image generation, are always refused.
- The text of answers. An answer that is sent in pieces (`stream`) cannot be cleaned, so it stops with an error where personal data would show.

**Tokens and cost.** After each call the gateway sends its number of tokens to `policyd` (`frontendPolicies` in `models.yaml`), without the prompt or the answer. Set the prices in the console under Query cost, AI models. A cost rule with a daily or monthly budget then covers warehouses and models together: when it is used up, the next call is refused. Calls that run at that moment can pass it, because their cost is known only at the end. If `policyd` is away for longer than the gateway keeps its log, those calls are missing from the cost.

What is not checked: in answers, the arguments of tool calls and the model's written reasoning. agentgateway does not show them to the hook. A tool that is then called through the tool gateway is checked there.

## Check the configuration

Needs the variables above, and a sign-in service that answers.

```bash
docker compose -f gateway/agentgateway/compose.yaml run --rm agentgateway --validate-only -f /etc/agentgateway/config.yaml
```

## Limits

- An agent does not see why QueryFlux refused a query, only that a rule may have. The reason is in QueryFlux's log and, for blocked queries, in the evidence ledger.
- Error messages, progress messages and notifications from a tool server do not pass the policy hook.
- Anyone who can change `config.yaml`, reach port 15000 or read `POLICYD_TOKEN` can switch the rules off.
