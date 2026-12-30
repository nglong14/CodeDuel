# CodeDuel

Real-time backend for 1v1 programming duels. Two players enter a FIFO queue, receive the same problem, and race to the first fully correct submission.

**Stack:** Go 1.26.6+, PostgreSQL 16, Redis 7, NATS JetStream, Docker; Kubernetes and AWS infrastructure via Pulumi (Python).
**Clients:** `duelcli`, a WebSocket test client, and a React browser client maintained separately in [CodeDuel-frontend](https://github.com/nglong14/CodeDuel-frontend).



https://github.com/user-attachments/assets/c020c8a8-8a09-4a6f-81f0-2a9632042356


## Run it locally

**Requires:** Go 1.26.6+ for the CLI and host-run roles, Docker, and Docker Compose. The Docker Judge requires a Linux Docker daemon with seccomp enabled and enforced CPU, memory, swap, and PID limits.

Configuration loads `.env` if present. If you do not already have one, copy the development defaults:

```sh
cp .env.example .env
```

1. Start PostgreSQL, Redis, NATS, migrations, Gateway, Match, Reaper, and the observability services.

   ```sh
   make up
   ```

2. Build the sandbox images and start Judge in a separate Compose stack:

   ```sh
   make sandbox-images
   make up-judge
   ```

3. Load the development-only fixture users (Alice and Bob). These are not part of
   the production migration sequence, so seed them explicitly:

   ```sh
   make seed-dev
   ```

4. Open two terminals and start the fixture players:

   ```sh
   make run-cli USER_ID=11111111-1111-1111-1111-111111111111
   make run-cli USER_ID=22222222-2222-2222-2222-222222222222
   ```

5. Type `join` in each client. Both receive `match_start`.

6. Submit a solution using one of the supported language names (`python`, `cpp`, `java`):

   ```text
   submit-file python /path/to/solution.py
   ```

   For a single-line program, use `submit <language> <code>`. The CLI remembers the match ID from `match_start` and prints judging/result events.

The fixture CLI commands mint development JWTs using `JWT_SECRET`; they are not a production sign-in flow. For a registered account, pass the token returned by login or registration:

```sh
go run ./tools/duelcli -url ws://localhost:8080/ws -token '<token>'
```

Stop services with `make down-judge` followed by `make down` to preserve database and Redis volumes. **`make migrate-down` rolls back migrations, and `make reset` removes development volumes and data.**

### Verify local telemetry

1. Start the stack and play a duel using the steps above. For the seeded Two Sum problem, a Python solution reads `n` and the target on the first line, then the numbers on the second line, and prints the matching zero-based indices in ascending order.
2. Open Grafana at `http://127.0.0.1:3000` and sign in with the local default `admin` / `admin`. In Explore, select Prometheus and query `up{job=~"gateway|match|judge|reaper"}`. All four values should be `1`. After the duel, check `codeduel_submissions_accepted_total`, `codeduel_matches_created_total`, and `codeduel_judge_execution_duration_seconds_count`.
3. In Explore, select Tempo and search for service `codeduel-gateway` and span `gateway.submit_code`. Open the submission trace and check for `submission.enqueue`, `judge.execute`, `judge.result.publish`, and `gateway.result.enqueue`. Match creation starts a separate trace, as does the new event Reaper queues when it resets an expired lease. Use the submission ID on the spans to find one.
4. Copy the trace ID and query Loki with `{service_name="codeduel-judge"} | trace_id="<trace-id>"`. Pad the ID on the left with zeros if Tempo displays fewer than 32 hex characters. Look for `submission completed` for the successful submission.

For a host-run role, set `CODEDUEL_METRICS_ADDR=127.0.0.1:9464` and choose a distinct port for each additional role. Use `curl http://127.0.0.1:9464/metrics` for a local scrape check. To send telemetry to the Compose backends, set `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://127.0.0.1:4318/v1/traces` and `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=http://127.0.0.1:3100/otlp/v1/logs`. Each setting enables its own signal. The bundled Prometheus targets are the Compose services.

`make up-judge` uses the development telemetry network created by `make up`. For a standalone Judge deployment, use `docker compose -f deploy/docker-compose.judge.yml up -d` with the appropriate data store addresses. Set `JUDGE_NATS_URL` to a reachable JetStream endpoint for standalone Compose. The local core publishes NATS on loopback only.

### Run roles directly on the host

Instead of `make up`, start only the dependencies and apply migrations:

```sh
make up-infra
make migrate
```

Then run `make run-gateway`, `make run-match`, `make run-judge`, and `make run-reaper` in separate terminals. Build sandbox images before starting Judge. Do not also run the Compose application roles on the same ports.

Use `make logs` / `make logs-judge` for Compose logs, and `make help` for all targets.

## What runs

The single `codeduel` binary selects a role with `--role=`.

| Role | Job |
| --- | --- |
| `gateway` | REST auth/readiness endpoints, player WebSockets, JWT validation, presence, and event fan-out. |
| `match` | Pairs the two oldest live players, creates matches, and relays submission events from the PostgreSQL outbox to JetStream. |
| `judge` | Claims submissions, executes Python, C++, or Java in a sandbox, and persists verdicts and winners. Docker is the local default; a Kubernetes Job executor is also implemented (see deployment caveat below). |
| `reaper` | Routes exhausted jobs to the dead-letter stream, recovers expired submission leases, enforces retry limits, and finishes expired matches. |
| `migrate` | Applies embedded SQL migrations. |

![CodeDuel architecture](./assets/codeduel-architecture.png)

Diagram source: [Eraser](https://app.eraser.io/workspace/QuL5MAUh4xotoI8tQm1w?diagram=aE7Tf70aCQ-DPEWmgvoi).

## How a duel works

1. Players send `join_queue` over WebSocket.
2. Match creates an active match and sends `match_start` to both players.
3. Players send `submit_code` with a match ID, request UUID, language, and source. Gateway validates membership and the deadline and stores the submission and its event in PostgreSQL in one transaction. Match publishes the event to the JetStream `SUBMISSIONS` work queue within `SUBMISSION_DISPATCH_INTERVAL` (five seconds by default), and retries until the broker accepts it.
4. Judge claims the submission with a leased attempt token and runs the authoritative code and tests from PostgreSQL.
5. The first full-pass result to claim an active match atomically establishes its winner. JetStream redelivers unacknowledged jobs. Reaper resets expired leases or marks the submission failed at the execution attempt limit.
6. At the deadline, new submissions are rejected. Once pending/running submissions have settled, Reaper compares each player's best completed tests-passed score, awarding the match to the higher score or declaring a draw on equal scores.

PostgreSQL is the source of truth. Redis provides FIFO matchmaking, connection presence, and best-effort event delivery through Pub/Sub. A player can have only one active match.

Submission retries are idempotent per player/request UUID: resend the same request ID and payload to recover the existing submission ID; reusing it with different content is rejected. Source code is limited to 64 KiB.

WebSocket notifications can be missed or repeated. Clients should deduplicate events using `event_id` where provided and fetch a match snapshot after reconnecting rather than rely on event replay.

## API

| Endpoint | Purpose |
| --- | --- |
| `POST /api/auth/register` | Create an account and receive a JWT. |
| `POST /api/auth/login` | Sign in and receive a JWT. |
| `GET /api/me` | Get the current user; requires `Authorization: Bearer <token>`. |
| `GET /api/me/match` | Get the caller's active match, otherwise their most recent match, or `{"match":null}` if none; requires bearer auth. |
| `GET /api/matches/{id}` | Get a match snapshot by ID if the caller played in it; requires bearer auth. |
| `GET /ws` | WebSocket endpoint for queueing and submissions; requires a JWT via `Authorization: Bearer` or `?token=`. |
| `GET /healthz` / `GET /readyz` | Liveness / dependency readiness checks. |

Example registration request:

```sh
curl -i -X POST localhost:8080/api/auth/register \
  -H 'Content-Type: application/json' \
  -d '{"email":"player@example.com","password":"hunter2hunter2"}'
```

Registration and login return `token`, `expires_at`, and `user`. Authenticated REST requests use `Authorization: Bearer <token>`.

Match endpoints return `{"match": ...}` with the public problem statement, constraints/examples, players and best scores, deadline/server time, outcome, and the caller's latest 100 submissions. `submissions_truncated` indicates older submissions were omitted. Hidden test inputs/outputs and opponent source code are not included.

### WebSocket protocol

Messages use a JSON envelope: `{"type":"...","data":{...}}`.

| Direction | Types |
| --- | --- |
| Client → Gateway | `join_queue`, `leave_queue`, `submit_code` |
| Gateway → Client | `ready`, `queued`, `queue_left`, `match_start`, `judging`, `result`, `match_end`, `error` |

For example, join matchmaking with `{"type":"join_queue"}`. `match_start` supplies a match ID, problem ID, and deadline; fetch the match snapshot for the problem details. A winning submission is reported through `result`; deadline resolution uses `match_end`.

The Gateway enforces same-origin browser WebSocket requests by default and closes connections when their access token expires. Use HTTPS/WSS outside local development, and avoid logging query-string tokens.

## Configuration and safety

See [.env.example](.env.example) for application settings. The host defaults use PostgreSQL at `localhost:5433`, Redis at `localhost:6379`, NATS at `localhost:4222`, and Gateway at `:8080`. Environment variables take precedence over `.env`; Compose configures its own internal dependency addresses.

- `APP_ENV` accepts `development`, `test`, or `production`.
- All application roles in one environment need the same JetStream-enabled `NATS_URL`. Give each environment its own NATS account or server because stream and consumer names are shared. For Pulumi deployments, provide a reachable broker with `pulumi config set --secret nats_url` in the environment stack. The stack does not provision NATS.
- Match publishes at most 32 submission events per `SUBMISSION_DISPATCH_INTERVAL` in each replica. `codeduel_submission_outbox_backlog` and `codeduel_submission_outbox_oldest_age_seconds` show events waiting for the broker.
- `SUBMISSION_ACK_WAIT` defaults to two minutes and must exceed `JUDGE_ATTEMPT_LEASE`. It applies when creating the shared Judge consumer. Existing durables keep their limits. Startup checks their actual acknowledgment windows and requires a finite delivery limit. Reaper moves jobs that exhaust the broker delivery limit (five by default) to `SUBMISSION_DLQ` and marks pending or expired submissions as infrastructure failures. See [JetStream operations](internal/bus/README.md).
- Before switching an existing installation, pause submissions and drain the old Redis judge stream with the old workers. Apply migration `000012_judge_delivery` before deploying all four roles together. Drain `judge_failure_outbox` before rolling back the migration. Migration `000013_submission_outbox` recovers pending PostgreSQL rows, but the new workers cannot replay Redis entries for completed submissions.
- Upgrading a running installation across `000013_submission_outbox` requires stopping Gateway, Match, Judge, and Reaper, migrating, then starting the new release. The `migrate` role refuses to apply it to an existing database unless `COORDINATED_CUTOVER=true` confirms those roles are stopped. With Compose, run `make down-judge` and `make down`, then `COORDINATED_CUTOVER=true make up` and `make up-judge`. For Kubernetes, follow the [coordinated cutover](infra/README.md#coordinated-cutover-submission-outbox-migration-000013).
- `REDIS_URL` takes precedence over `REDIS_ADDR`; `redis://` supports credentials/database selection and `rediss://` enables TLS.
- `AUTH_TOKEN_TTL` defaults to `24h`, and `MATCH_DURATION` to `10m`.
- `JUDGE_*` controls executor selection, concurrency, images, resource limits, and execution timeouts. `REAPER_*` controls recovery intervals and retry limits.
- `LOG_LEVEL` and `LOG_FORMAT` configure structured logging (`text` or `json`).

Set a strong `JWT_SECRET` in production. The Gateway rejects missing, default, or shorter-than-32-byte production secrets.

Docker Judge containers have no network, run as non-root, use a read-only root filesystem, drop capabilities, and have CPU, memory, PID, output, and timeout limits. Docker daemon access is effectively host-root access: run public Docker Judge workers separately from the Gateway and databases. Separate local Compose stacks do not provide separate-host isolation. For hostile multi-tenant workloads, use stronger isolation such as gVisor, Kata Containers, or microVMs. `JUDGE_SANDBOX_RUNTIME=runsc` selects gVisor on a Docker host where it is installed.

## Kubernetes and AWS deployment

Deployment code is included, but it should not be confused with a fully verified public service:

- [`deploy/k8s/`](deploy/k8s/) contains Kustomize base manifests and `dev`/`prod` overlays for application workloads/configuration, migration Jobs, ingress, RBAC, and network policy.
- [`infra/shared/`](infra/shared/) provisions shared AWS infrastructure and cluster resources with Pulumi: VPC, EKS, separate application/sandbox node groups, network-policy enforcement, the gVisor RuntimeClass, RDS, ElastiCache, immutable ECR repositories, controllers, logging, and monitoring.
- [`infra/env/`](infra/env/) provisions per-environment namespaces, credentials/secrets, database bootstrap Jobs, and log groups.
- [`infra/scripts/bootstrap_backend.sh`](infra/scripts/bootstrap_backend.sh) initializes the S3 Pulumi state backend/stacks. Platform changes are explicit operations through `make infra-up-*` or the separately approved [Infrastructure workflow](.github/workflows/infrastructure.yml).
- [`infra/scripts/deploy_env.sh`](infra/scripts/deploy_env.sh) deploys **application releases only**, with no Pulumi calls. All four images share an immutable full-commit-SHA tag; dev builds missing images from a clean matching checkout, while prod only accepts complete published releases. The release's exact configuration and migration Job are applied and awaited before workload rollout.
- [`.github/workflows/deploy.yml`](.github/workflows/deploy.yml) deploys dev on pushes to `main` or manual dispatch, then promotes to prod. Configure required CI checks through branch protection, main-only environment deployment rules, and required reviewers on `prod` and `infrastructure`. Application deployment requires `AWS_REGION`, `ECR_REGISTRY`, and `EKS_CLUSTER_NAME`, not Pulumi credentials.

See the [infrastructure runbook](infra/README.md) for first-time adoption of existing resources, deployment commands, backup/recovery procedures, and verification limits. Do not apply this cleanup to an existing cluster without reviewing that adoption sequence.

**Kubernetes Judge limitation:** the Job executor expects `/opt/codeduel/harness` in each sandbox image, but the sandbox Dockerfiles currently do not install it. Kubernetes executor unit tests use simulated pod results; deployment readiness does not prove that a submission can be graded. Use the Docker path for local duels until the harness and real Kubernetes execution are verified.

## Verify changes

```sh
make lint
go mod verify
go build -v ./...
go test ./... -race
```

Run the PostgreSQL, Redis, and NATS integration tests.

```sh
make test-integration
```

Use `make test-integration-run` if dependencies are already running. Integration tests are opt-in through `CODEDUEL_INTEGRATION=1`. They use Redis DB 15, temporary PostgreSQL databases, and isolated JetStream streams. Set `REDIS_TEST_ADDR`, `POSTGRES_TEST_DSN`, or `NATS_TEST_URL` to override the connections. NATS defaults to `nats://127.0.0.1:4222`. Use disposable test services.

`make test-docker-integration` builds and exercises real Docker sandbox containers with `CODEDUEL_DOCKER_INTEGRATION=1`; run it only on a disposable local or dedicated Judge host.

Additional deployment checks:

```sh
make compose-check
make k8s-check        # requires kubectl; uses kubeconform when installed
make infra-deps      # installs Python dependencies into infra/.venv
make infra-lint
make infra-test
```

CI runs Go lint/build/race-enabled unit tests, builds sandbox images, validates Kubernetes manifests, and runs infrastructure lint, mock tests, release-script regression tests, and real Kustomize rendering checks. Same-repository pull requests also run AWS previews and publish rendered release manifests. The read-only preview role does not attempt server-side `kubectl diff` writes. Database/Redis and real sandbox integration suites are not currently run by CI.

## Repository layout

| Path | Contents |
| --- | --- |
| `cmd/codeduel/` | Single application entry point and role selection. |
| `internal/gateway/`, `internal/match/`, `internal/judge/`, `internal/reaper/` | Role implementations. |
| `internal/auth/`, `internal/submission/`, `internal/proto/` | Accounts, durable submission admission/dispatch, and WebSocket messages. |
| `internal/infrastructure/`, `internal/redisx/` | PostgreSQL/Redis setup, embedded SQL migrations, and Redis queue primitives. |
| `tools/duelcli/` | Interactive WebSocket test client. |
| `deploy/`, `infra/`, `.github/workflows/` | Local Compose stacks, sandbox images, Kubernetes manifests, AWS infrastructure, and CI/CD. |

## Current boundaries

No rating system, spectators, or replay yet. The browser client lives in the separate [CodeDuel-frontend](https://github.com/nglong14/CodeDuel-frontend) repository, not under this backend's build or CI. Matchmaking is FIFO, and problem selection currently always picks the oldest problem (the migrations seed Two Sum). Player notifications use Redis Pub/Sub without a durable client replay log. JetStream retains judge work until acknowledgment; at its count or size limit, new submissions wait in the PostgreSQL outbox. Application-level rate limiting is not implemented, so public exposure needs abuse protection.
