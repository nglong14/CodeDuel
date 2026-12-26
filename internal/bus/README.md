# JetStream transport

Open the adapter with `bus.OpenJetStream` and close it when the owning process stops.
Reopening the adapter preserves retained messages and the settings and positions
of existing durables. `JetStreamOptions` sets submission limits when creating
the shared worker durable. Use `ConfigureWorkQueue` to change those limits on
an existing durable. Gateway and Match publish jobs here. Judge pulls them and Reaper runs the dead-letter handler. Player notifications still use Redis Pub/Sub.

| Stream | Subject | Retention |
| --- | --- | --- |
| `SUBMISSIONS` | `submission.created.v1` | Work queue. The shared `judge` pull durable removes jobs on acknowledgment. |
| `MATCH_EVENTS` | `match.created.v1` | Limits-based replay for independent named durables. |
| `USER_EVENTS` | `judge.completed.v1` | Limits-based replay for independent named durables. |
| `SUBMISSION_ADVISORIES` | `$JS.EVENT.ADVISORY.CONSUMER.MAX_DELIVERIES.SUBMISSIONS.judge` | Work queue. The `dead-letter` pull durable removes advisories after processing. |
| `SUBMISSION_DLQ` | `submission.created.v1.dlq` | Limits-based retention for exhausted submissions. |

All streams use file storage and cap retention at 24 hours, 100,000 messages, or
256 MiB, whichever comes first. Limits-based streams discard the oldest records
at those bounds; work queues enforce the same bounds and also remove messages on
acknowledgment. Event publishes
use the event ID as `Nats-Msg-Id`. The submission, match, user, and DLQ streams
deduplicate publishes for ten minutes within each stream. Consumers explicitly
acknowledge individual deliveries. Submission workers default to a two-minute
acknowledgment window and a maximum of five broker deliveries. Choose a window
above the processing and cleanup time. PostgreSQL counts judge attempts
independently of broker deliveries. Event and advisory consumers allow unlimited
deliveries with a 30-second acknowledgment window.

Run `RunDeadLetters` to transfer exhausted jobs. The handler reads persisted
advisories, publishes the original payload and diagnostic headers to the DLQ,
then invokes Reaper before deleting the source and acknowledging the advisory.
Reaper marks unclaimed or expired work failed in PostgreSQL, preserving live
claims and completed results. Malformed payloads stay in the DLQ for inspection. The source stream and
sequence form the DLQ publish ID, so a retry within the deduplication window
reuses the same record. A publish or callback failure leaves the source intact and the
advisory eligible for redelivery. `RunDeadLetters` returns failures to its caller.
[NATS guidance on max-delivery advisories](https://docs.nats.io/learn/monitoring/advisories-and-events)

`Memory` implements the same publish, subscribe, receive, and settlement contracts.
Use `Advance` to expire acknowledgment deadlines and the deduplication window
deterministically in unit tests. The memory bus retains events for its lifetime
and allows unlimited retries. Real-broker tests cover JetStream retention and
advisory handling.

``` mermaid
---
config:
  layout: dagre
  flowchart:
    curve: step
    nodeSpacing: 40
    rankSpacing: 60
    useMaxWidth: true
---
flowchart TD
    Players["Players"] -->|"Submit code over WebSocket"| Gateway["Gateway"]
    Gateway -->|"Commit submission"| DB[("PostgreSQL")]
    DB -->|"Read pending submissions"| Match["Match role"]

    subgraph JS["NATS JetStream"]
        Jobs["SUBMISSIONS<br/>Work queue"]
        DLQ["Retained dead-letter subject"]
    end

    Gateway -->|"submission.created.v1"| Jobs
    Match -->|"submission.created.v1"| Jobs
    Jobs -->|"One shared durable pull consumer"| Judge["Judge workers"]
    Judge -->|"Claim attempt, load tests, commit verdict"| DB
    Judge -->|"Acknowledge handled job"| Jobs
    Jobs -->|"Max-delivery advisory"| Handler["DLQ handler"]
    Handler -->|"Copy original job and delivery details"| DLQ

    Handler -->|"Fail pending or expired work"| DB
    Redis[("Redis<br/>Matchmaking, presence and Pub/Sub")]
    Judge -->|"Publish results"| Redis
    Redis -->|"Deliver notifications"| Gateway
    Gateway -->|"Send result over WebSocket"| Players
    Match -->|"Commit match state"| DB
    Match -->|"Publish match start"| Redis
```