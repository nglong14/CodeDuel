# CodeDuel architecture diagrams

Open the `.excalidraw` files in [Excalidraw](https://excalidraw.com) to edit them. The PNG files are rendered previews.

| Diagram | Editable source | Preview |
| --- | --- | --- |
| Current repository architecture | [current.excalidraw](current.excalidraw) | [current.png](current.png) |
| Proposed architecture | [proposed.excalidraw](proposed.excalidraw) | [proposed.png](proposed.png) |

## Sources and scope

The current diagram describes repository commit `f5acf51`, including local execution and the checked-in AWS deployment configuration. It does not assert that the AWS resources are deployed. Primary sources:

- [Project README](../../README.md), particularly “What runs,” “How a duel works,” telemetry, deployment limitations, and current boundaries.
- [Gateway](../../internal/gateway/run.go), [match creation](../../internal/match/create.go), [submission admission](../../internal/submission/service.go), and [pending dispatch](../../internal/submission/dispatch.go).
- [Redis keys](../../internal/redisx/keys.go), [judge work queue](../../internal/redisx/judge_queue.go), [judge worker](../../internal/judge/service.go), [durable judge state](../../internal/judge/store.go), and [recovery](../../internal/reaper/service.go).
- [Versioned event contracts](../../internal/proto/events.go), [telemetry](../../internal/app/telemetry.go), [Compose](../../deploy/docker-compose.yml), [Kubernetes manifests](../../deploy/k8s/base), and the [infrastructure runbook](../../infra/README.md).

The proposed diagram follows [CodeDuel: microservices, NATS JetStream, Terraform, problem pipeline](https://app.notion.com/p/CodeDuel-microservices-NATS-JetStream-Terraform-problem-pipeline-42b0df90dde0816e9d67c40d7621b3f2), last edited December 3, 2026. It presents the intended target across the proposal’s phases, rather than a rollout sequence or a claim of implementation.

The proposal’s context predates the repository’s telemetry and versioned event contracts. Those foundations appear in the current diagram as implemented. Redis Streams and Pub/Sub, the shared database access pattern, Pulumi, and oldest-problem selection remain current; NATS, the service split, automated problem pipeline, ratings, and Terraform remain proposed.

## Reading the proposed diagram

- Service arrows connect to the shared JetStream backbone, not individual stream ownership boundaries. The three named streams are exactly those in the proposal; it does not fully specify subject routing, pairing command contracts, or a match-outcome event name.
- PostgreSQL ownership is logical: service-owned tables or schemas, with no cross-service SQL. The proposal does not settle physical database topology or the complete ownership of auth, execution, and recovery tables. The Match and Ratings labels show their stated responsibilities; the Judge and Reaper communicate through contracts rather than sharing SQL ownership.
- Each state-changing producer commits its own state and outbox row together. A relay publishes with retry, stable event IDs, and trace headers. The proposal requires idempotent consumers and a DLQ, with the DLQ implementation still open.
- The problem pipeline uses the proposal’s exact milestone events: `problem.draft.v1`, `problem.validated.v1`, and `problem.published.v1`. Intermediate stage subjects and pipeline stream names are unspecified. Generation is optional; curated imports can supply problem content. Validation reuses the Judge executor abstraction; this does not add a new synchronous Judge-service RPC.
- Human review is an approval gate. Approved, published versions enter the playable catalog served to Match over gRPC.
- AWS and GCP illustrate separate environments with the same module and release interfaces. GCP is the suggested second provider, not a finalized provider choice or an active cross-cloud runtime. Both branches converge on a shared deployment *pattern*, not a shared live cluster or broker.
- The Kubernetes Judge executor’s missing grading harness is a present limitation from the repository README. The current diagram includes this because deployment readiness alone does not establish functional grading.

Both diagrams follow the supplied reference style with pastel subsystem boundaries, white component cards, technology logos, and color-coded orthogonal arrows. Shapes, labels and arrows are editable in Excalidraw. The logos are embedded SVG assets from [Devicon](https://github.com/devicons/devicon) and the [CNCF NATS artwork](https://github.com/cncf/artwork/tree/main/projects/nats). The PNG previews are visually checked after rendering.
