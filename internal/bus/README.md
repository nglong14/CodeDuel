# JetStream transport

Open the adapter with `bus.OpenJetStream` and close it when the owning process stops.
Reopening the adapter preserves retained messages and the settings and positions
of existing durables. `JetStreamOptions` sets submission limits when creating
the shared worker durable. Use `ConfigureWorkQueue` to change those limits on
an existing durable. Match relays jobs here from the PostgreSQL outbox. Judge pulls them and Reaper runs the dead-letter handler. Player notifications still use Redis Pub/Sub.

| Stream | Subject | Retention |
| --- | --- | --- |
| `SUBMISSIONS` | `submission.created.v1` | Work queue. The shared `judge` pull durable removes jobs on acknowledgment. |
| `MATCH_EVENTS` | `match.created.v1` | Limits-based replay for independent named durables. |
| `USER_EVENTS` | `judge.completed.v1` | Limits-based replay for independent named durables. |
| `SUBMISSION_ADVISORIES` | `$JS.EVENT.ADVISORY.CONSUMER.MAX_DELIVERIES.SUBMISSIONS.judge` | Work queue. The `dead-letter` pull durable removes advisories after processing. |
| `SUBMISSION_DLQ` | `submission.created.v1.dlq` | Limits-based retention for exhausted submissions. |

All streams use file storage. `MATCH_EVENTS`, `USER_EVENTS`, and `SUBMISSION_DLQ`
expire records after 24 hours and discard the oldest at 100,000 messages or
256 MiB. `SUBMISSIONS` has the same caps but never expires a job: when full it
rejects new publishes, which stay in the outbox until capacity returns.
`SUBMISSION_ADVISORIES` has neither expiry nor caps, because an exhausted job is
recovered only through its advisory; advisories are bounded by the jobs still
queued. Opening the adapter applies this to existing streams and keeps their
messages. Work queues also remove messages on acknowledgment. Event publishes
use the event ID as `Nats-Msg-Id`. The submission, match, user, and DLQ streams
deduplicate publishes for ten minutes within each stream. Consumers explicitly
acknowledge individual deliveries. Submission workers default to a two-minute
acknowledgment window and a maximum of five broker deliveries. Choose a window
above the processing and cleanup time. PostgreSQL counts judge attempts
independently of broker deliveries. Event and advisory consumers allow unlimited
deliveries with a 30-second acknowledgment window.

Judge requests immediate redelivery for malformed submissions. For a live
lease it waits until lease expiry plus one Reaper interval. For an expired
lease it waits one interval. Each retry consumes a broker delivery attempt.

`RunDeadLetters` publishes the exhausted payload and diagnostic headers to
the DLQ, invokes Reaper, deletes the source and acknowledges the advisory.
Failed transfers are delayed while the consumer processes other advisories.
The source stream and sequence form the DLQ publish ID so retries within
the deduplication window reuse the same record.

Admission commits each submission with a row in `submission_outbox`. The Match
relay publishes it with a stored event ID and, once the broker acknowledges,
records the stream sequence and execution attempt and removes the row in one
transaction. A failed publish is retried after `SUBMISSION_DISPATCH_INTERVAL`.
If the commit fails after the broker accepted the event, the retry reuses the ID:
JetStream drops it within the deduplication window, and Judge's claim handles a
later duplicate. A duplicate acknowledgment removes the row without recording a
sequence.

A delivery proves that the broker accepted the event, so neither Judge nor Reaper
waits for the relay. The event ID names a dispatch generation. A lease reset
queues a new one. Judge acknowledges deliveries of superseded generations, and
its claim records the sequence and attempt if the relay has not. When the current
generation exhausts its deliveries with nothing recorded and no claim, Reaper
queues a new generation, which replaces any outbox row. Otherwise it fails pending
or expired work only when the event ID, stream sequence, and attempt all match.
Stale advisories, live claims and completed results are left alone. Malformed
payloads stay in the DLQ for inspection.

Reaper commits infrastructure failures together with one `judge_failure_outbox`
row per player. Every tick retries due notifications and removes successful
ones individually. A crash after Redis accepts a publish but before the row
is removed can repeat the same stable event ID. Redis Pub/Sub still provides
best-effort delivery to connected clients.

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
    DB -->|"Read submission outbox"| Match["Match role"]

    subgraph JS["NATS JetStream"]
        Jobs["SUBMISSIONS<br/>Work queue"]
        DLQ["Retained dead-letter subject"]
    end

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
