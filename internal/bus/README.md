# JetStream transport

Open the adapter with `bus.OpenJetStream` and close it when the owning process stops.
Reopening the adapter preserves retained messages and the settings and positions
of existing durables. `JetStreamOptions` sets submission limits when creating
the shared worker durable. Use `ConfigureWorkQueue` to change those limits on
an existing durable. The live CodeDuel roles currently use Redis.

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
then deletes the source and acknowledges the advisory. The source stream and
sequence form the DLQ publish ID, so a retry within the deduplication window
reuses the same record. A publish failure leaves the source intact and the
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
    Gateway -->|"Commit submission and outbox row together"| DB[("PostgreSQL")]
    DB -->|"Read pending outbox rows"| Relay["Outbox relay"]

    subgraph JS["NATS JetStream"]
        Jobs["SUBMISSIONS<br/>Work queue"]
        MatchEvents["MATCH_EVENTS<br/>Retained lifecycle events"]
        UserEvents["USER_EVENTS<br/>Retained player notifications"]
        DLQ["Retained dead-letter subject"]
    end

    Relay -->|"submission.created.v1"| Jobs
    Jobs -->|"One shared durable pull consumer"| Judge["Judge workers"]
    Judge -->|"Claim attempt, load tests, commit verdict"| DB
    Judge -->|"Acknowledge handled job"| Jobs
    Jobs -->|"Max-delivery advisory"| Handler["DLQ handler"]
    Handler -->|"Copy original job and delivery details"| DLQ

    Judge -->|"judge.completed.v1 per recipient"| UserEvents
    UserEvents -->|"Durable consumption and reconnect replay"| Gateway
    Gateway -->|"Send result over WebSocket"| Players

    Match["Match role"] -->|"Commit match state"| DB
    Match -->|"match.created.v1"| MatchEvents
    MatchEvents -->|"Replay retained lifecycle events"| Consumers["Match-event consumers"]

    Redis[("Redis<br/>Matchmaking and presence")]
    Gateway -.-> Redis
    Match -.-> Redis
```