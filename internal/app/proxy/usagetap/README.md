# Response usage parser

`usagetap` observes response usage and can correlate a Responses WebSocket
turn with its client request tier. It has no networking, credentials, pricing
or persistence, and does not modify forwarded bytes.

```go
p := usagetap.ForResponse("/v1/responses", "text/event-stream")
p.Feed(chunk)
usage := p.Finish(transportCompleted)
```

Instances are single-owner. `Snapshot` returns a value; `Finish` is idempotent.
`FeedEvent` accepts decoded events; `NewWebSocket` observes uncompressed server
frames. Do not mix event feeds with buffered partial byte feeds.

Observation is limited to 1 MiB per JSON body, SSE event, NDJSON line or WebSocket message.
Without `Content-Type`, at most 64 bytes distinguish JSON from SSE. Unknown endpoints skip
body parsing; unsupported media types remain unknown. Forwarded bytes never change.
Responses retain at most 128 IDs; repeated IDs replace snapshots, distinct IDs
sum. Missing IDs cannot establish multiple turns. Overflow, malformed identities,
unsupported encoding/compression or lost observability remains unknown.

Absent counts are `UnknownTokens` (`-1`), not zero. `Source` distinguishes reported,
partial, unknown and not-applicable evidence; reported does not guarantee every
count exists. OpenAI/Gemini input includes cached tokens; Responses also reports
some cache writes within the input total. Anthropic input excludes its separate
cache reads/writes. OpenAI reasoning and Anthropic thinking are
included in output; Gemini thoughts are separate. Normalize downstream without
double-counting. An absent or invalid Anthropic thinking breakdown does not
invalidate billable output. A prior breakdown is not reused if output changes
without an updated thinking count. Models and tiers are exact upstream
assertions, never price guesses. In Chat Completions, `service_tier: null` is an
absent optional tier, not a conflicting model identity. Gemini's tier comes from
`usageMetadata.serviceTier`, where `unspecified` also counts as absent, or else
from the `x-gemini-service-tier` header.

## Responses WebSocket turn observer

Call `SetTurnObserver(func(WebSocketTurn))` on a Responses `WebSocket` before
feeding bytes to receive one immutable snapshot per server-observed response.
Callbacks run synchronously during `Feed` or `Finish` and must not call back
into the tap. Response IDs are used only in memory, never exposed in the
callback. Missing or oversized IDs are ineligible for callbacks but keep the
legacy aggregate behavior. At most `MaxWebSocketTurns` (4,096) distinct IDs can
emit per socket, including pending starts emitted by `Finish`. Once full, new
IDs are ignored so replayed terminal events cannot become new rows.

The first terminal wins, even without counts. Later snapshots may revise only the aggregate.
`Started` records the first `response.created` or `response.in_progress` (zero if absent);
`Ended` records the terminal or observation cutoff. Failed, cancelled and unmatched turns are
incomplete. An oversized text message leaves aggregate usage unknown and pending turns
incomplete, without stopping forwarding. Only a fresh `response.created` can establish a
subsequent measurable turn; a terminal or progress event alone cannot. Without a pending turn
to record the gap, turn observation stops. Invalid framing still disables observation.

`Activity` tells the proxy when it can close a connection without cutting off a
response: it returns when a message last passed and whether a response is running
or about to start. It follows OpenAI's lanes (`stream_id`) and steering, and keeps
counting requests that can no longer be matched to their responses. It is the only
method that is safe for concurrent use.

`FeedClient` accepts masked client frames and shares the same serialized owner
as `Feed` and `Finish`. It captures only the allowlisted `response.create`
service tier and local request time. A single pending create is matched to a
fresh `response.created` ID. Overlapping unacknowledged creates or an observation
gap in the framing drop request attribution without changing previously matched
turns or otherwise valid response usage. An oversized or over-depth client
message loses metadata for the next creation but does not disable matching once
that creation has been acknowledged.

## Venice provider-reported charges

`ForVeniceChatCompletions` is enabled only for the canonical Venice API route
(`https://api.venice.ai/api/v1`) and a successful response from the exact
`/api/v1/chat/completions` endpoint on that origin. Missing or mismatched
response URL evidence does not qualify. Other providers never use this adapter.
Only identity-encoded JSON or SSE is supported (including bounded framing
inference when `Content-Type` is absent).

The charge comes from a top-level `cost` or from `usage.cost` in the JSON
response or final SSE data chunk before an optional `[DONE]`. If both fields
are present, only `usage.cost` is used. The final chunk replaces earlier
candidates; cumulative or replayed values are never added across chunks.
`usd` and `diem` are nonnegative JSON numbers (either or both may be present);
`diam` is ignored. At 1 DIEM = 1 USD, sum exact decimals before rounding half-up
to USD micros. The cost object is bounded to 512 bytes, each counted numeric
token to 64 bytes and its exponent to ±64. Duplicate charge fields, unknown
denominations other than `diam`, invalid counted amounts, overflow, framing
loss, and incomplete transport give no charge.

`Usage.VeniceCostMicros` (`venice_cost_micros` in JSON) is omitted when no valid
charge was observed. A non-nil zero is real evidence. Charge validity does not
require valid token counters; `Usage.Source` continues to describe token evidence.
No raw charge bytes are retained in the snapshot.

`costs.NewUsageObserver` handles concurrent transport reads/close, panic isolation
and publishing before terminal persistence. A Responses WebSocket can report
usage on client close or shutdown when all observed response starts have matching
terminal counters and framing ends cleanly. Unfinished turns, missing usage, or
truncated frames remain partial or unknown. Counts are not bills. Protocol, boundary,
replay and cancellation tests define the detailed behavior.

## Request insights and response diagnostics

Request settings are observed separately by the adjacent `requestmeta` package;
this parser still never reads request bodies. The HTTP proxy records optional
`request_meta` and `response_meta` alongside the unchanged usage/money snapshots.
JSON-backed history/export is additive; old rows remain unobserved, not defaults.

`Parser.ResponseMetadata` returns finite terminal status/incomplete/finish enums,
at most 16 indexed choice/candidate reasons (indices 0–127), and the evidenced
Anthropic cache-write 5m/1h and native web-search/web-fetch request counters.
Gemini's omitted proto3 index zero participates even in multi-candidate replies.
Different reasons produce `mixed`, not first-choice success. Cumulative events
replace their indexed reasons/counters; replay does not add them. Oversized lists,
duplicates or malformed optional diagnostics conservatively qualify diagnostics,
without poisoning otherwise valid usage. Unknown free-form reasons are never
retained. TTL counters are never additions to the parent write counter. Pricing
uses `Usage.CacheWrite1h`, which is set only when both TTL counters are reported
and add up to that parent; otherwise the split is unknown. Compatible cache-write extensions with
unverified accounting semantics remain unobserved.

Diagnostics distinguish completed transport from usage completeness: an observed
provider `incomplete`/`failed` status is still an exact diagnostic assertion, not
successful inference or a complete bill. Truncation/framing loss makes metadata
partial. EventStream and Responses WebSocket wrappers preserve diagnostics; WS
turns carry only the first terminal's own metadata, never the handshake's HTTP
request settings or another turn's identifiers/settings. Responses connection
records do not inherit a turn's finish diagnostics. HTTP terminal diagnostic
uncertainty is monotonic, including usage-free terminals and both cancellation
spellings; bounded in-memory response identities detect mixed responses without
exposing IDs or changing established usage accounting.

## Gemini Interactions create responses

`ForHTTPResponse` recognizes `POST /interactions`, `/v1/interactions` and
`/v1beta/interactions` relative to the configured upstream root. The dedicated
`gemini_interactions` tap observes synchronous, identity-encoded JSON only. It
retains a bounded 128 KiB JSON skeleton, eliding strings once they exceed the
1 KiB string budget. The parser checks UTF-8, escapes, nesting, duplicate keys
and trailing data, including skipped values. Nesting, elisions, output blocks,
steps and errors have independent limits. Large media values do not increase
retained memory. Incomplete or invalid responses publish no usage or status
assertions; diagnostics are marked partial.

The summary includes documented status, model, available aggregate token
counters, counts of text and audio outputs, a recognized inline audio MIME type
and an error count. Inline bytes measure encoded data after JSON unescaping;
the tap neither decodes media nor retains media, text or error details in its
snapshot. `audio_blocks` counts all audio blocks of `model_output` steps, including
URI-only or empty blocks. `inline_audio_bytes` counts only inline data. Tokens are never inferred
from encoded bytes or synthesized from separate reported counters.

`Usage.LyriaCompleted` is typed completion evidence, not a charge. It requires
an exact versioned create request on the canonical HTTPS Developer API authority,
a complete 2xx `completed` response for a recognized Lyria model, absent or
standard tier, and exactly one model-output audio block with inline data. A
second audio block makes a single song ambiguous even when only one block has
inline data. Compatible gateways can expose the summary but cannot attest
first-party completion.
