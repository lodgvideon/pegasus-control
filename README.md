# pegasus-control

Control plane for [pegasus](https://github.com/lodgvideon/pegasus) load testing —
**LTaaS (Load Test as a Service)**. A single-node, SQLite-backed HTTP service
that stores load-test scenarios, triggers runs of the pegasus CLI, and serves
run history as JSON. Federated repo of pegasus.

- **Pure Go**, no CGo — `modernc.org/sqlite` is the only non-stdlib dependency.
- Self-service: one `POST /api/v1/runs` triggers a load test and streams results
  into run history.
- Ships as a static binary in a `scratch` container.

## Quickstart

```bash
# 1. Start the service (token defaults to "dev-secret-token")
PEGASUS_CONTROL_TOKEN=my-secret docker compose up --build

# 2. Create a scenario (inline pegasus YAML lives in source.inline)
curl -s -XPOST localhost:8080/api/v1/scenarios \
  -H 'Authorization: Bearer my-secret' -H 'Content-Type: application/json' \
  -d '{"name":"billing-smoke","source":{"format":"yaml","inline":"rps: 10\nduration: 30s\n"}}'

# 3. Trigger a run (returns 202 + a run id, status "pending")
curl -s -XPOST localhost:8080/api/v1/runs \
  -H 'Authorization: Bearer my-secret' -H 'Content-Type: application/json' \
  -d '{"scenario_id":1}'

# 4. Poll run status + parsed summary
curl -s localhost:8080/api/v1/runs/1 -H 'Authorization: Bearer my-secret'
```

> The `scratch` image contains only `pegasus-ctl`. Triggering an actual run needs
> the `pegasus` binary available to the container (bake it into the image or
> mount it and point `-pegasus-bin` at it). Scenario CRUD works without it.

## API

All `/api/` routes require `Authorization: Bearer <token>`. `/healthz` is public.

| Method | Path                  | Body / Result                                   |
|--------|-----------------------|-------------------------------------------------|
| GET    | `/healthz`            | `{"status":"ok"}`                               |
| POST   | `/api/v1/scenarios`   | `{name, source:{format,inline}}` → `201` Scenario |
| GET    | `/api/v1/scenarios`   | `200` `[]Scenario`                              |
| POST   | `/api/v1/runs`        | `{scenario_id}` → `202` Run (pending)           |
| GET    | `/api/v1/runs/{id}`   | `200` Run (status + summary) / `404`            |

A run moves through `pending → running → succeeded|failed`. The pegasus JSON
summary is parsed into `summary` and the verbatim output preserved in
`summary.raw`.

## Local development

```bash
make test     # run the full suite
make build    # static binary -> bin/pegasus-ctl
make run TOKEN=dev-secret-token   # start on :8080
```

Flags: `-addr` (`:8080`), `-db` (`pegasus-control.db`), `-pegasus-bin`
(`pegasus`), `-token` (required), `-run-timeout` (`30m`).

## Architecture

```
cmd/pegasus-ctl   HTTP server entry point + graceful shutdown
internal/api      net/http handlers, JSON DTOs, async run orchestration
internal/auth     bearer-token middleware (constant-time compare)
internal/runner   exec pegasus CLI, stream output, parse summary, drain-then-kill
internal/store    SQLite scenario + run storage (prepared statements)
internal/schema   shared wire structs (semver-ready; future pegasus/schema/v1)
```

Runs execute in a background goroutine under a server-bounded `-run-timeout`, so
the triggering request returns immediately and the client polls for results.
