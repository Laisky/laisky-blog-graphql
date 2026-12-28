# Complete Telegram monitor alerts

`TelegramMonitorAlert(type, token, msg)` now preserves the full chosen message.
It authenticates with the existing alert token, loads the existing subscriptions
and sends only to those recipients. The wire message remains
`type + " >>>>>>>>>>>>>>>>>> \n" + msg`. Literal Markdown/HTML, Unicode, whitespace
and URL strings are not escaped as a formatting dialect, redacted or cut.
An empty body remains valid and sends its existing type/header.

## Text, documents and admission

`settings.telegram.max_len` now selects the text-versus-document threshold; it
never truncates content. Its default remains 3000. Values from 1 through 4096
are accepted; invalid values use 3000. The count covers the complete formatted
message in conservative UTF-16 units. A smaller setting routes more alerts to
files instead of deleting their tails. Other bot messages keep their existing
send methods and formatting behavior.

Messages within that threshold use plain `sendMessage` JSON without a parse
mode, with link previews disabled. Larger messages use `sendDocument`, a fixed
`alert.txt` filename, no caption and the exact complete UTF-8 message bytes.
Document delivery adds no application file, persistent archive, endpoint or recipient.
Each recipient/call gets a fresh request/reader.

The complete formatted message is limited to **2 MiB**, including its type and
header. Oversized or invalid UTF-8 input is rejected intact before throttling,
authorization or sending. The service validates again before HTTP. This budget
fits the SDK's configurable 1 MiB complete alert plus the receiver header; the
SDK still defaults to 16 KiB and must be configured explicitly for larger inputs.
No record or field is replaced with an oversized marker. This limit applies
after GraphQL parsing, not before request-body allocation. Deployed proxy and
HTTP ingress budgets need separate release qualification; the source tests prove
loopback RPC handling, not production ingress or recipient delivery.

## Acceptance, failures and retries

The receiver makes one context-bound HTTP attempt per unique subscriber. Duplicate
subscription rows do not produce duplicate sends within a single mutation. It
preflights invalid/empty subscriber lists before attempting any send. Existing
fail-closed throttling and constant-time token validation remain authoritative.

Authentication and throttling run in this order:

1. **Canonical credentials.** The type and the token are put in the form
   `alert_types` stores and the token check compares: surrounding whitespace is
   trimmed, and an empty value, a null byte, or more than 100 runes (type) or 64
   runes (token) is refused with the DAO's `sanitize alert type: …` or
   `sanitize push token: …` error. Nothing is spent. Every later step uses that
   canonical name, so `" name "` and `"name"` share one budget.
2. **Credential directory.** Both entrypoints share a keyed-digest directory. In
   GraphQL, a known pair reserves delivery capacity before its authoritative
   MongoDB check. An invalid or canceled check, or a request that ended before
   its send is kept (even after a successful check), releases any per-type
   reservation that has not already been replaced by refill. The shared send
   pays for the check. The webhook checks credentials before spending delivery
   capacity.
3. **Bounded fallback.** Unknown or unverifiable pairs use a separate budget of
   one MongoDB lookup per second, with burst and concurrent lookup limits of five.
   Only a successful lookup can spend delivery capacity. This lets a token
   created or rotated on another replica work before the directory refreshes.
   A pair the fallback lookup accepts is remembered, so its later uses are
   known and do not spend the fallback budget again. When the fallback budget is exhausted, GraphQL returns `deny by throttle`
   and the webhook returns 503: callers should retry. Under sustained guessing,
   first-use credentials may be delayed; known cached credentials retain their
   delivery capacity. Failed checks never create per-type delivery state.

The directory reads at most 10,000 oldest credentials. A miss starts a read
only when the copy is due:

- every 30 seconds for a healthy copy, however many misses arrive, so anonymous
  traffic cannot make MongoDB scan the collection more often;
- one second after a failed read, or after an alert type is created or re-keyed
  in this process;
- at once after storage refuses a pair the copy held, such as a rotated token.

Failed reads retain known pairs. MongoDB remains authoritative for every
accepted credential. Each read has a 5-second deadline that the directory
enforces itself. At the deadline the read fails and its waiters continue even
if the loader is still blocked, for example closing its cursor on a stalled
connection. No other read starts until that loader returns, and its late result
is dropped. Closing an unfinished cursor has its own 2-second deadline, so a
stalled `killCursors` no longer waits for the driver's 30-second connection
timeouts. One read runs at a time, and at most 32 misses wait for it.
A miss past that limit does not wait: it answers from the copy as it stands, so
a pair the copy lacks takes the bounded fallback at once. A slow read therefore
holds at most 32 requests, however many arrive. Known pairs never wait. When
misses go past the limit, a WARN entry, written at most once a minute, reports
the limit and the running total.

After a read, an INFO entry `alert credential directory reads`, written at most
once a minute, gives the counters since startup:

- reads by reason (`initial`, `interval`, `local_change`, `retry`,
  `storage_refusal`);
- failed and timed-out reads, and late loaders whose results were dropped;
- alert types copied in total and by the last read;
- the last and the longest read's duration;
- pairs remembered after the fallback accepted them;
- misses that did not wait.

Alert on `timed_out_total` or `late_loaders_total` growing. A rising
`reads_interval` with a rising `alert_types_copied_total` shows how much
scanning the refresh cadence costs. Each copied alert type allocates about
0.6 KB while a read runs.

Budgets are token buckets that refill from elapsed time when read; they run no
goroutine and need no shutdown. Every budget starts full, at its burst. Earlier
versions started one with a second's worth (`*_per_sec`) and refilled it to the
burst, so a start at the burst only matches what an idle type already had. A
per-type budget that has refilled fully
is dropped, which changes no decision because a missing budget is a full one, so
retained state is bounded by recent sends rather than by the number of alert
types. Validating the throttle settings at startup builds nothing. A GraphQL
delivery-budget refusal returns `deny by throttle`; the server logs which budget
refused at debug level and a throttle summary with counters at most once a minute.
Fallback saturation returns the same GraphQL error without that delivery-budget
summary.

Text success requires a provider acknowledgement whose text exactly matches the
sent message. Documents require a message ID and file ID; if file size is present
it must match. This confirms the provider's response contract, not a user's read
or an independently downloaded document. Missing, changed, oversized or malformed
responses produce an unconfirmed outcome without fallback or resend. Context
cancellation closes the actual request and prevents later recipients from starting.

API rejection, transport failure and partial fanout return visible GraphQL errors.
Errors contain safe counts/status/API code/retry-after metadata; they do not echo
bot-token URLs, raw API descriptions or application message bytes. Cancellation
and deadline causes remain discoverable through `errors.Is`. Rejected,
unconfirmed and unattempted recipients are counted separately from accepted ones.

There are **no automatic retries**, including for 429. A caller may explicitly
retry the full request, honoring a provider retry-after. Unconfirmed sends can
still be duplicates because Telegram's external acknowledgement and the database
write cannot be made atomic.

## Semantic duplicate notification suppression

After normal authentication and rate-limit admission, recognized structured
incident alerts and typed Cloud Monitoring incidents share a per-alert-type,
per-recipient rolling **one-hour window**, beginning only with a successful
Telegram acknowledgement. Repeated observations do not extend that window.
Delivery to one recipient does not suppress retries for other recipients.
An in-flight matching attempt cannot be reported as confirmed; it returns a
retryable incomplete fanout (pending). The legacy response for ordinary
unsuppressed fanout is unchanged.

The versioned fingerprint uses stable service/logger/level/message,
error family, category, stage, status, operation and target labels from the
recognized logger envelope. Trace/request/task IDs, timestamps, timings and
stack diagnostics are not identity. Absolute URL targets use bounded canonical
HTTP scheme/host/port even when a route label is present; ambiguous URL-only
targets bypass deduplication. Unknown opaque text, ambiguous envelopes,
unstructured or oversized error details and unknown Cloud Monitoring incident
states retain original delivery. Known renderer startup resource exhaustion
uses a narrow error template; otherwise exact bounded error details distinguish
causes. OPEN and RESOLVED Cloud Monitoring incidents never suppress each other.
Telegram receives the original complete text/document unchanged.

PostgreSQL uses a unique hashed key, an atomic lease (two minutes), and
server-side timestamps for the ACK window. A storage failure degrades to the
older authenticated/limited send instead of losing the first alert. A rejected
or unconfirmed provider attempt never opens a suppression window. Failed
finalization or a crash may cause a later duplicate rather than silent loss.
No raw event journal is added: the fixed-size state holds only a hash, lease
nonce, timestamps, decisions and aggregate counts, with periodic bounded cleanup after
24 hours of inactivity. Cleanup timing does not define suppression. Optional claim/finalization
share one bounded per-fanout database budget (at most two seconds, and at
most a fifth of the remaining caller deadline per operation); after any
storage fault or exhausted budget remaining recipients use ordinary delivery.
The existing authenticated ingress budgets remain in force even for repeats.
Low-frequency logs report suppressed/pending/degraded totals without message
content or subscriber identifiers.

Semantic suppression is enabled by default where the existing settings.db.mcp PostgreSQL pool is configured. To temporarily restore previous behavior, set
`settings.telegram.semantic_dedup.disabled: true` before starting the service.
No new database or credential is needed. Native database acceptance is
run deliberately in an isolated local environment or by manual dispatch
of the telegram-alert-postgres-contract workflow, consistent with fast-CI
cadence; ordinary PR updates keep lightweight checks.

References: [PostgreSQL INSERT ON CONFLICT](https://www.postgresql.org/docs/current/sql-insert.html),
[locking clauses](https://www.postgresql.org/docs/current/sql-select.html),
[Alertmanager grouping and repeat policy](https://prometheus.io/docs/alerting/latest/configuration/),
and [OpenTelemetry error classification](https://opentelemetry.io/docs/specs/semconv/attributes-registry/error/).

A successful SDK `Send` is still local queue admission; the SDK's asynchronous
sender does not create a recipient-delivery receipt.

## MongoDB indexes

Each time the telegram service starts, it makes sure the monitor database has two
indexes before it serves anything:

- **`alert_types` `name_1`, unique on `name`.** Every credential check by name
  uses it: the GraphQL mutation's, the webhook's and the fallback lookup's.
  Without it, each check read the collection until it found the name, and a
  guessed name read every alert type. Uniqueness also keeps concurrent creations
  of one name to one alert type. `CreateAlertType` creates by upserting on
  `name`, and MongoDB lets concurrent upserts each insert a document unless a
  unique index covers the filter. With the index, one creation wins and the
  others report that the name already exists.
- **`user_alert_relations` `alert_id_1`, not unique.** It serves the subscriber
  lookup of every delivered alert. Duplicate subscription rows stay allowed.

The step is idempotent and changes no stored document:

- An index already on the field is kept as it is, whatever its name. If it is
  not unique where it should be, is hidden or partial, or has another collation
  than the collection's, a WARN entry `monitor index falls short and is kept as
  it is` lists the problems at every start.
- A missing index is created, with an INFO entry `create monitor index`.
- If stored alert types repeat a name, or more than one lacks a name, the unique
  build fails. The index is then created without uniqueness, so lookups are
  still indexed, and an ERROR entry reports it.

To make such an index unique, remove the duplicate alert types, drop the index
with `db.alert_types.dropIndex("name_1")` and restart: the next start creates it
unique. On MongoDB 6.0 or later, `collMod` with `prepareUnique` and then
`unique` converts it in place instead.

If the indexes cannot be listed or created within a minute, for example because
the database user lacks `createIndex` (the `readWrite` role includes it), the
telegram service does not start. That aborts startup when the `telegram` task is
enabled, as any other telegram service error does. A rollback leaves the indexes
in place, and earlier releases work with them.

## Cloud Monitoring webhook

`POST /webhook/gcp/alerts/cloud-monitoring` lets a Google Cloud Monitoring
notification channel reach an alert type directly, because Monitoring has no
Telegram channel and its webhook body cannot be shaped into the GraphQL mutation.
Inbound third-party webhooks live under `/webhook/<provider>/`.

The route is always mounted. When the Telegram service did not start, it answers
503, as the GraphQL mutation reports the service unavailable, so Monitoring sees a
retryable outage instead of a missing route. It follows the same internal prefix
and public-root fallback as the SSO routes:

| `settings.web` | Mounted paths |
| --- | --- |
| Neither prefix set (default `url_prefix` is `/mcp`) | `/mcp/webhook/gcp/alerts/cloud-monitoring` only |
| `url_prefix: /mcp`, `public_url_prefix: /` (the example and the deployed configuration) | `/mcp/webhook/gcp/alerts/cloud-monitoring` and `/webhook/gcp/alerts/cloud-monitoring` |
| Any other `public_url_prefix` | `<url_prefix>/webhook/gcp/alerts/cloud-monitoring` only |

Use whichever mounted path your ingress forwards to the gateway.

Use the `webhook_basicauth` channel type:

| Label | Value |
| --- | --- |
| `url` | `https://<gateway><mounted path>?env=<label>` |
| `username` | The alert type |
| `password` | The alert type's push token |

`env` is optional: 1–32 ASCII letters, digits, `_` or `-`. It labels each message and
falls back to the incident's `scoping_project_id`. `webhook_tokenauth` is not
supported, because it would put the push token in the URL. Refreshing an alert type's
token also requires updating the channel's password.

The receiver renders the incident as literal text and sends it through the same
subscriber path as `TelegramMonitorAlert`, so subscribers, the type header,
throttling and the acknowledgement rules above all apply unchanged:

```text
<alert_type> >>>>>>>>>>>>>>>>>>
[PROD] OPEN CRITICAL: <policy>
condition: <condition>
resource: <resource>
<summary>
started: <RFC 3339 UTC>
ended: <RFC 3339 UTC, closed incidents only>
<console URL>
```

Empty optional fields are omitted. The state word is derived, never guessed:

| Notification | State word |
| --- | --- |
| `state` is `open`, in any case | `OPEN` |
| `state` is `closed`, in any case | `RESOLVED` |
| `version` is `test` (the console's **Test Connection**, which says `OPEN`) | `TEST` |
| Any other or missing `state` | `UNKNOWN-STATE` |

`started_at` and `ended_at` accept `null`, `""`, `0` (all meaning absent) or
non-negative decimal Unix seconds, as a JSON number or string, up to
9999-12-31T23:59:59Z. A fraction is truncated. Any other spelling, such as an
exponent, sign, hex, `NaN` or a later year, is a schema violation and answers 400.

### Admission order

1. A request without credentials gets the 401 challenge Monitoring requires, with
   no lookup.
2. Both parts are normalized, then checked against the shared credential
   directory. Known pairs are checked against MongoDB. Unknown or unverifiable
   pairs use the separate bounded fallback described above; a valid remote
   rotation can therefore work immediately. An exhausted fallback answers 503
   so the sender retries. An invalid credential answers 401 after verification.
   A failed directory read retains known pairs, while a truncated read copies
   at most the oldest 10,000 alert types.
3. `env`, the body (1 MiB at most) and the JSON are checked, and only then are the
   shared and the alert type's send budgets spent, together. The request is
   already authenticated, so unlike `TelegramMonitorAlert` it reserves nothing
   before the MongoDB check, and neither budget is spent when either is empty.
   A request that ended while its body was read, such as a sender that
   disconnected, answers 503 without spending either budget.
   A throttled send answers 429 with
   `Retry-After: 1`, since every throttle bucket refills at least one send per
   second.
4. Delivery to all subscribers must finish within 20 seconds, well under
   Cloudflare's 125-second origin read timeout. Google publishes no webhook
   timeout. A send still running at the deadline is cancelled and the request
   answers 503.

Responses carry a status only:

| Status | Meaning | Sender should |
| --- | --- | --- |
| 204 | Every subscriber has a fresh acknowledgement or an active acknowledgement for the same semantic incident | Stop |
| 400 | Invalid `env`, unreadable body, invalid JSON, a timestamp outside the forms above, or no `incident` | Stop; a retry cannot help |
| 401 | Missing or refused credentials, with a `WWW-Authenticate` challenge | Send credentials; Monitoring needs this first response |
| 413 | Body over 1 MiB, refused rather than truncated | Stop |
| 429 | The alert type or total throttle denied the send; carries `Retry-After` | Retry later |
| 503 | Telegram service, authoritative storage or throttle unavailable; fallback lookup capacity exhausted; delivery deadline reached; or some subscribers not confirmed. Fallback exhaustion carries `Retry-After: 1`; provider retry information is forwarded when available | Retry; subscribers already accepted may see a duplicate |

Logs carry only the alert type, the derived state, and the incident ID when it
is 1–64 letters, digits, `.`, `_` or `-` (otherwise only its length). Policy,
condition, resource, summary, URL and timestamp values are never logged, and no
decode error quotes the body. Refused credentials are counted rather than
logged one by one: `refuse cloud monitoring credentials` is a WARN entry written
at most once a minute while credentials are refused, with `refused_total`
counting every refusal since startup. Alert on that message: while it repeats,
either a channel's password is wrong or someone is guessing. Guesses can consume
the separate bounded MongoDB lookup budget and delay credentials that are not
yet in the directory, including first-use or remotely rotated credentials.
Already cached pairs do not consume that fallback budget.

### Edge rate limit

A Cloudflare WAF rate-limiting rule for the path is recommended, with the
**Block** action, because Monitoring cannot solve a Managed Challenge. On
Business or Enterprise plans, count only `http.response.code eq 401`, so that
successful deliveries never count. On the Free plan the rule counts every
request per IP over 10 seconds. Either way, set the threshold well above
Monitoring's own bursts: one channel can receive up to 1,000 notifications at
once, and each may first draw a 401 challenge.

The rule only limits the request volume one address can send. It is not what
keeps channels delivering by itself: guessers below any threshold, or spread
over many addresses, can consume the bounded authoritative fallback budget.
That can delay credentials absent from the directory. The separate directory
refresh happens at most every 30 seconds on misses. It runs sooner after a
failed read or a local credential change, and it is not the fallback lookup
limit. At most 32 requests wait for a refresh; the rest go straight to the
fallback, so a slow MongoDB read cannot accumulate waiting requests.

### Delivery guarantees

The durability is what Monitoring's webhook offers, and it is weaker than a Pub/Sub
subscription. Monitoring publishes no retry count or window for webhooks. Its only
statement found is a 2020 blog post saying it retries a few times and then drops the
notification. There is no queue here either, so an alert that arrives during a
gateway or storage outage, or that the send throttle defers past Monitoring's
retries, may never reach Telegram. A failed delivery shows up in Monitoring's
`notification_channel_events` log. Keep an independent channel, such as email, on
any policy whose alert must not be lost. If loss is unacceptable, use a Pub/Sub
channel and a worker that acknowledges only after delivery, rather than this route.
See [the source notes](../ref/cloud_monitoring_webhook_20261103.md).

To adopt it, run the old and new paths side by side before retiring one:

1. Release the gateway, then confirm through the production ingress that an
   unauthenticated `POST /webhook/gcp/alerts/cloud-monitoring` answers 401 with a
   `WWW-Authenticate: Basic` header.
2. Add a log alert on the refusal warning above, so a wrong channel password is
   noticed, and the recommended [edge rate limit](#edge-rate-limit).
3. Create the channel and click **Test Connection**. The subscribers should see a
   `TEST` message.
4. Add the channel to one policy next to the existing notification path, and compare
   one open and one resolved incident.
5. Add it to the remaining policies, then retire the old path.

## Qualification and release

Synthetic tests use only loopback HTTP, a synthetic bot token and synthetic IDs.
They cover full text/Unicode, 20 KiB and 1 MiB documents, byte/UTF-16 boundaries,
invalid inputs, token/throttle failures, partial fanout, duplicate rows, explicit
retry, ambiguous responses, real cancellation and safe errors. The opt-in
`GRAPHQL_TEST_ALERT_SDK_FIDELITY=1` campaign requires a temporary modfile selecting
the exact qualified SDK136 source; it tests the actual SDK hook through real
GraphQL and receiver HTTP. It does not silently upgrade the production module or
claim that the older pinned SDK preserves hook content. No real bot notification
is sent by these tests.

Keep the receiver fix Draft until its exact release is approved. Merging current
master automatically publishes the GraphQL image and deploys b1; a source-only
review is not deployment authorization. SDK136 merge approval, actual caller
configuration/adoption and production ingress/notification acceptance remain
separate gates for crawler92/75. Rollback pins the prior image through the normal
immutable procedure; no schema or persisted-data migration is required. Rolling
back reintroduces the former clipping defect, so receivers should be upgraded
before callers rely on complete large alerts. The schema and mutation arguments
are unchanged for old clients.

## Optional 24-hour scoped alert journal

This optional journal is an exception to the default transport-only contract,
and does not change provider delivery. The journal records accepted authorized **ingress occurrences** for exactly
one selected monitor alert type and subscriber, before provider delivery.
It is not a Telegram chat archive or delivery receipt, and is independent
of notification deduplication. No other bot messages or unrelated channels
are retained. Unknown legacy inputs remain visible as metadata-only events;
the projection keeps only known operational service/severity/category,
HTTP status, recognized error family, arrival time and payload byte count.
No raw text, stack, URL, token, recipient IDs or arbitrary field values are
stored or exposed. Exact retries of a typed GCP incident/state/body share an
internal hash; different incident states or content remain separate.
Legacy requests without a stable event ID remain distinct occurrences.

Configure all three settings with the existing PostgreSQL pool:

- `settings.telegram.alert_journal.alert_id`: immutable monitor alert type
  ObjectID, not its editable name or push token.
- `settings.telegram.alert_journal.owner_uid`: exact positive Telegram user ID
  who is subscribed to that alert type.
- `settings.telegram.alert_journal.reader_key_hash`: SHA-256 hex of the
  explicitly authorized existing MCP API key (not a push/join token).
  The standard MCP authenticator still verifies the key using existing
  authentication/cache policy; the configured digest alone grants nothing.

An absent or partial scope disables the journal and route. The database role
already used by `settings.db.mcp` must create the two additive tables/indexes.
No new database or secrets are introduced. To read, use the existing MCP
Bearer header on `GET /api/telegram/alerts?limit=50&cursor=...` (normal URL
prefix variants apply). No recipient, alert type, scope or filter parameters
are accepted. Current subscription membership is checked on each read.
An unverified/rejected credential receives 401, a different verified key or
removed membership 403, malformed cursor/query 400, storage unavailable 503.
Responses are no-store. Limit 1–100 (default 50); capture the returned cursor
only after processing every event in the page. A missing cursor starts at
the currently available 24-hour window. Poll by continuing the last cursor;
events are ordered by committed stream sequence, not wall time.

Every query excludes older rows independently of periodic cleanup. A hard
20,000-row cap per stream may truncate the recent window under bursts;
`gap`, `gap_count`, `earliest_sequence`, `high_watermark` and
`coverage_since` explicitly describe observed truncation, expired cursor,
writer restarts and detected append failures. `best_effort=true` is always
returned: optional storage failure must not change existing Telegram
delivery; a crash while storage is unavailable can lose events before a
durable gap can be recorded. Restart advances the durable continuity counter
conservatively. Do not claim exact completeness or recover previous chat
history. Journal write errors warn with no payload and permit original fanout.
Journal admission waits at most two seconds and at most one fifth of the
remaining caller deadline, including bounded rollback, so optional storage
contention cannot consume the entire provider delivery budget.

Each projected row is at most 1 KiB JSON plus database/index overhead;
20,000 rows therefore bound the retained projection payload to about
20 MiB per configured stream, plus PostgreSQL row/index/WAL overhead.
Minute cleanup deletes up to 5,000 expired rows per pass. Native database
acceptance runs deliberately in an isolated local environment or by manual
dispatch of the telegram-alert-postgres-contract workflow. For an ordinary
stream with 100 alerts/day, projection content is at most 100 KiB/day.

References: [PostgreSQL row locking](https://www.postgresql.org/docs/current/sql-select.html),
[transaction isolation](https://www.postgresql.org/docs/current/transaction-iso.html),
[unique constraints](https://www.postgresql.org/docs/current/ddl-constraints.html).
