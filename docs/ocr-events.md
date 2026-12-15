# OCR events (`ocr-event v1`)

`ocr serve` sends a signed event at each step of a review chain to the systems that subscribed. This file is the
contract between OCR and those systems.

## Settings

| Setting | Meaning |
|---|---|
| `OCR_SERVE_ADMIN_ADDR` | `host:port` of the admin listener. Empty turns the subscription API off. It must differ from `OCR_SERVE_ADDR`. |
| `OCR_SERVE_ADMIN_TOKEN` | Bearer token of the admin API (secret, also `_FILE`). Empty: every admin route answers 503. |

The public listener (`OCR_SERVE_ADDR`, also under `/ocr/`) never serves the admin routes. Bind the admin listener to an
internal address only.

Data in `OCR_SERVE_DATA_DIR`:

| Path | Content |
|---|---|
| `subscriptions.json` | Subscriptions with their secrets (mode 0600, written atomically). |
| `outbox/` | One file per pending delivery. A restart keeps them. |
| `ocr.db` | SQLite database (pure Go, no cgo) with the history of review and fix sessions. Schema migrations run at start. |

## Admin API

All routes need `Authorization: Bearer <OCR_SERVE_ADMIN_TOKEN>`: 401 for a missing or wrong token, 503 when OCR has no token.

| Route | Answer |
|---|---|
| `GET /api/admin/check` | 200 `{"status":"ok"}` |
| `PUT /api/subscriptions/{consumer}` | 200 with the subscription (no secret). Upsert. |
| `GET /api/subscriptions/{consumer}` | 200 with the subscription, 404 when unknown. |
| `DELETE /api/subscriptions/{consumer}` | 204, also for an unknown consumer. Pending deliveries of the consumer are dropped. |

`{consumer}` matches `^[a-zA-Z0-9._:-]{1,128}$`. The `PUT` body:

```json
{ "url": "https://plane.example/api/v1/integrations/ocr/webhook/my-workspace/",
  "secret": "at-least-16-characters",
  "kinds": ["review.started", "review.finished", "fix.started", "fix.finished", "chain.finished"] }
```

`url` is an absolute http or https URL, `secret` has 16 to 256 characters, `kinds` is a non-empty subset of the five kinds.
A wrong value gives 400. The subscription answer:

```json
{ "consumer": "plane:plane.example:my-workspace", "url": "https://plane.example/api/v1/integrations/ocr/webhook/my-workspace/",
  "kinds": ["chain.finished", "review.started"], "createdAt": "2026-12-15T01:00:00Z", "updatedAt": "2026-12-15T01:00:00Z" }
```

## Delivery

- `POST <url>` with `Content-Type: application/json`, the raw JSON body, and two headers:
  `X-Signature-256: sha256=<hex HMAC-SHA256 of the raw body with the subscription secret>` and `X-OCR-Event-Id: <id>`.
- A subscription gets only the kinds it chose. A receiver ignores kinds it does not need and answers 200.
- 2xx: done. 4xx except 408 and 429: dropped, with a log line. Any other answer, a network error and a redirect: retried
  after 10 s, 30 s, 1 min, 5 min, 15 min, then every hour, for at most 24 hours. The timeout of one request is 10 s.
- Delivery is at least once. A receiver drops a repeat by `id`.
- OCR only writes the event to disk when a round raises it. A round never waits for the network.

## Envelope

| Field | Meaning |
|---|---|
| `contract` | Always `ocr-event v1`. |
| `id` | `ocr:<chain id>:r<round>:<kind>`. A round that runs again after a restart sends the same id. A new chain (a new `/review`, a new CI trigger) has a new chain id, so its events are not repeats. |
| `kind` | One of the five kinds. |
| `occurredAt` | UTC time of the event. |
| `provider` | `github` or `gitlab`. |
| `repo` | GitHub `owner/name`, GitLab full path. The same strings that git-event-hub sends. |
| `number` | PR or MR number. |
| `branch` | Source branch of the PR. |
| `headSha` | The PR head the step ran on. |
| `chain` | `round`, `maxRounds` (fix rounds in force) and `startedAt` (when the chain began). |
| `data` | Fields by kind, below. |

`harness` is a display name: `Codex`, `Claude Code`, `Antigravity`, `OCR` (in-process engine), or the CLI id when it is
none of these.

`sessionId` is the session id of the CLI run of the step, as the CLI itself reports it: `session_id` of the Claude
result, `thread_id` of the Codex `thread.started` event, `conversation_id` of the Antigravity result. The CLI gives it
when the run ends, so the `started` events carry `"sessionId": ""` and the `finished` events carry the id. A step that
runs several CLI calls (a review in batches) has one id per call: `sessionId` is the first one and `sessionIds` lists
all of them in the order they came. A step whose CLI gave no id has `"sessionId": ""` and `"sessionIds": []`; the event
still goes out.

## Kinds

### `review.started`

```json
{
  "contract": "ocr-event v1",
  "id": "ocr:4f2a9c1b7d03:r1:review.started",
  "kind": "review.started",
  "occurredAt": "2026-12-15T01:02:03Z",
  "provider": "gitlab",
  "repo": "vtc/nt",
  "number": 128,
  "branch": "fix/NT-12-login",
  "headSha": "1111111111111111111111111111111111111111",
  "chain": { "round": 1, "maxRounds": 3, "startedAt": "2026-12-15T01:02:00Z" },
  "data": { "sessionId": "", "harness": "Codex", "scope": "full" }
}
```

`scope` is `full` (whole PR) or `commit` (one fix commit).

### `review.finished`

```json
{
  "contract": "ocr-event v1",
  "id": "ocr:4f2a9c1b7d03:r1:review.finished",
  "kind": "review.finished",
  "occurredAt": "2026-12-15T01:09:40Z",
  "provider": "gitlab",
  "repo": "vtc/nt",
  "number": 128,
  "branch": "fix/NT-12-login",
  "headSha": "1111111111111111111111111111111111111111",
  "chain": { "round": 1, "maxRounds": 3, "startedAt": "2026-12-15T01:02:00Z" },
  "data": {
    "sessionId": "0199a213-81c0-7800-8aa1-bbab2a035a53",
    "sessionIds": ["0199a213-81c0-7800-8aa1-bbab2a035a53"],
    "harness": "Codex",
    "findings": 2,
    "startedAt": "2026-12-15T01:02:03Z",
    "finishedAt": "2026-12-15T01:09:40Z",
    "status": "done",
    "reportOnly": false
  }
}
```

`status` is `done`, `failed` or `timed_out`. `findings` is the number of findings of the review. In a report-only round
(`reportOnly: true`: the round limit was passed, there is no fixer, or the PR is a fork) it is the number of issues left
after the Verify run. A step that fails sends `review.finished` with `status` `failed` or `timed_out` before the chain ends.

### `fix.started`

```json
{
  "contract": "ocr-event v1",
  "id": "ocr:4f2a9c1b7d03:r1:fix.started",
  "kind": "fix.started",
  "occurredAt": "2026-12-15T01:09:41Z",
  "provider": "gitlab",
  "repo": "vtc/nt",
  "number": 128,
  "branch": "fix/NT-12-login",
  "headSha": "1111111111111111111111111111111111111111",
  "chain": { "round": 1, "maxRounds": 3, "startedAt": "2026-12-15T01:02:00Z" },
  "data": { "sessionId": "", "harness": "Claude Code" }
}
```

A report-only round sends no `fix.started` and no `fix.finished`.

### `fix.finished`

```json
{
  "contract": "ocr-event v1",
  "id": "ocr:4f2a9c1b7d03:r1:fix.finished",
  "kind": "fix.finished",
  "occurredAt": "2026-12-15T01:16:10Z",
  "provider": "gitlab",
  "repo": "vtc/nt",
  "number": 128,
  "branch": "fix/NT-12-login",
  "headSha": "1111111111111111111111111111111111111111",
  "chain": { "round": 1, "maxRounds": 3, "startedAt": "2026-12-15T01:02:00Z" },
  "data": {
    "sessionId": "3f0c1c1e-8d6a-4c52-9d1c-0a7f4d6c9e11",
    "sessionIds": ["3f0c1c1e-8d6a-4c52-9d1c-0a7f4d6c9e11"],
    "harness": "Claude Code",
    "fixed": 2,
    "commitSha": "2222222222222222222222222222222222222222",
    "commitUrl": "https://git.example/vtc/nt/-/commit/2222222222222222222222222222222222222222",
    "startedAt": "2026-12-15T01:09:41Z",
    "finishedAt": "2026-12-15T01:16:10Z",
    "status": "done"
  }
}
```

`commitSha` and `commitUrl` are empty strings when nothing was pushed. `headSha` of the envelope stays the head the step
started on; the pushed commit is `commitSha`.

### `chain.finished`

```json
{
  "contract": "ocr-event v1",
  "id": "ocr:4f2a9c1b7d03:r2:chain.finished",
  "kind": "chain.finished",
  "occurredAt": "2026-12-15T01:24:00Z",
  "provider": "gitlab",
  "repo": "vtc/nt",
  "number": 128,
  "branch": "fix/NT-12-login",
  "headSha": "2222222222222222222222222222222222222222",
  "chain": { "round": 2, "maxRounds": 3, "startedAt": "2026-12-15T01:02:00Z" },
  "data": {
    "result": "passed",
    "reason": "",
    "rounds": 2,
    "startedAt": "2026-12-15T01:02:00Z",
    "finishedAt": "2026-12-15T01:24:00Z",
    "headSha": "2222222222222222222222222222222222222222"
  }
}
```

`result`:

- `passed`: the chain ended with a success, the last review was not skipped as oversize, the last round has no issue
  left, and every round reviewed all its files and fixed all the issues it judged real. `reason` is empty.
- `needs_person`: the chain ended but a person has to act. `reason` is one of `review_skipped` (oversize PR),
  `limit` (round limit passed with findings left), `engine` (no fixer), `fork`, `push` (the fix could not be pushed),
  `no_edit` (the fix changed no file), `moved` (the branch moved and the fix conflicts), `issues_left` (Verify reported
  issues it did not fix), `partial_review` (some files of a round could not be reviewed).
- `failed`: a round failed. `reason` is the public error text (secrets removed, one line, at most 300 characters).

`headSha` in `data` is the head the result applies to. A stale round (a newer review replaced its chain) sends its step
events but no `chain.finished`.

## Sessions

Each review step and each fix step has one row in the `sessions` table of `ocr.db`. The row key `id` is
`ocr:<chain id>:r<round>:<review|fix>`; it names the step and makes a step that runs again after a restart update its
row. The other columns: `provider`, `repo`, `number`, `branch`, `chain_id`, `round`, `step` (`review` or `fix`),
`harness`, `status` (`running`, `completed`, `failed`), `started_at`, `finished_at` (Unix nanoseconds, `0` while
running), `findings`, `fixed`, `commit_sha`, and `harness_session_ids` (a JSON array with the session id of every CLI
run of the step, empty ids left out). A step that runs again keeps its first start time and adds the new ids to the
list. OCR keeps no prompt and no transcript: the harness session ids lead to them.
