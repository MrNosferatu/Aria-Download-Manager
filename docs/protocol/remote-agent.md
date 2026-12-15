# Remote agent protocol (v1)

Wire protocol between the **manager** (desktop, Go), the **agent** (Android,
AB Download Manager fork) and the **relay** (VPS). Implements
[the use case](../use-cases/remote-android-downloader.md).

## 1. Overview

```
            LAN (preferred)                       Remote
manager ──ws://phone:7339/adm──→ agent    manager ──wss──→ relay ←──wss── agent
```

- One message format everywhere: an **envelope** carrying an encrypted **payload**.
  LAN and relay carry the same envelopes, so both sides have one code path.
- The relay only routes and stores envelopes. It cannot read payloads.
- The manager still opens **no listening port**: it only dials out.

## 2. Crypto

libsodium on both sides (the manager: Go's x/crypto `nacl/box` and `crypto/ed25519`; Android: Lazysodium).

- **Identity:** each device has one long-term Ed25519 key pair. Its X25519 form
  (`crypto_sign_ed25519_*_to_curve25519`) is used for encryption.
- **Device id:** `base32(blake2b(pk_ed25519, 10 bytes))`, lowercase, no padding
  (16 chars).
- **Payload encryption:** `crypto_box_easy(payload, nonce, peer_x25519_pk,
  own_x25519_sk)`, 24-byte random nonce. Authenticates the sender and works offline,
  which the mailbox needs.
- **Not in v1:** forward secrecy. A stolen long-term key decrypts recorded traffic.
  Acceptable for v1; revisit with a Noise KK handshake for live links.

## 3. Envelope

JSON text frame, one per WebSocket message:

```json
{
  "v": 1,
  "from": "<device id>",
  "to": "<device id>",
  "id": "<uuid4>",
  "seq": 42,
  "eph": false,
  "nonce": "<base64>",
  "box": "<base64>"
}
```

| Field | Meaning |
|---|---|
| `id` | Unique per message. Receivers drop ids already seen (keep last 4096 per peer). |
| `seq` | Per sender→receiver counter, +1 per non-ephemeral message. Receiver applies in order; holds gaps up to 30 s, then asks for a resync (`sync.request`). |
| `eph` | Ephemeral (progress ticks). Never stored in the mailbox, no `seq`, no ack. |
| `box` | Encrypted payload. |
| `pk` | Only on `pair.request`: the sender's Ed25519 key (base64), since the phone cannot open a box from a key it does not know yet. `device_id(pk)` must equal `from`. |

Decrypted **payload**:

```json
{ "type": "job.add", "ts": 1765400000000, "body": { },
  "id": "<uuid4>", "seq": 42, "eph": false, "from": "<id>", "to": "<id>" }
```

`ts` is the sender's clock in ms, for display only. `id`, `seq`, `eph`, `from`
and `to` repeat the envelope's: the receiver rejects the message if any differ,
so the relay cannot reorder, replay as new, or redirect messages.

The box is a standard libsodium `crypto_box_easy` of the UTF-8 JSON payload.
Reference implementation: `internal/remote/protocol.go`.

Senders persist `seq` counters, unacked messages and seen ids across restarts.

### Acks

Every non-ephemeral message is acked by the receiver with `ack {id}` (itself
ephemeral). The sender resends unacked messages on reconnect.

## 4. LAN transport

- Agent listens on TCP **7339** (configurable), path `/adm`, plain `ws://`
  (payloads are already encrypted).
- Discovery: the manager uses the address from the pairing link, then the `lan`
  the agent sends in every `hello` (the agent sends one when its network changes).
  (mDNS `_adm-agent._tcp` is reserved for later.)
- Frames are the relay's: `{"t":"env","env":{...}}`, so both links share one code path.
- After the socket opens the manager sends `hello`, resends what is unacked, and
  `sync.request`; the agent answers `hello` (with its current `lan` address) and
  `sync.snapshot`. Envelopes from unpaired senders are dropped, except `pair.request`.
- The manager keeps the relay connection up as well, for the mailbox and presence,
  and sends over the LAN while it works. The agent answers on the link a message came
  in on, else the relay.

## 5. Relay

Service on the VPS: `wss://<host>/adm/relay`. Small, stateless apart from the
mailbox. Implementation: [`relay/`](../../relay/README.md).

### 5.1 Auth

Relay frames are plain JSON (not envelopes):

1. Relay → `{"t":"challenge","nonce":"<base64 32 bytes>"}`
2. Client → `{"t":"auth","pk":"<ed25519 pk base64>","sig":"<sign(nonce)>"}`
3. Relay → `{"t":"ok","id":"<device id>"}`, or `{"t":"denied","message":..}` and closes.

Any key may connect; the relay holds no account list. Optional: a shared
`relay_token` in the auth frame to stop strangers from using the VPS.

### 5.2 Routing

- Client sends envelopes as `{"t":"env","env":{...}}`; the receiver gets the same frame.
- `env.from` must be the authenticated id, else `{"t":"error","id":..,"message":..}`.
- `to` online → forwarded at once.
- `to` offline and `eph:false` → stored in `to`'s mailbox. `eph:true` → dropped.
- On connect the relay delivers the whole mailbox in arrival order.
- Client confirms with `{"t":"del","ids":[...]}` once processed; the relay deletes them.
- Presence: `{"t":"watch","ids":[...]}` → relay sends `{"t":"presence","id":..,"online":bool}`
  now and on change. `{"t":"unwatch","ids":[...]}` stops it.
- A second connection with the same key replaces the first.

### 5.3 Limits

- Mail TTL: 7 days (config). Expired mail is dropped; the sender learns through the
  missing ack (row shows *Expired on relay*).
- Per-mailbox cap: 50 MB / 10 000 messages (config). Over the cap → `{"t":"full","id":..,"to":..}`
  to the sender, and the envelope is dropped.
- Envelope max: 1 MB (a job carrying many cookies is a few KB).

## 6. Messages

Direction: **M** manager, **A** agent.

### Session

| Type | Dir | Body |
|---|---|---|
| `hello` | both | `{name, app, version, features: [..]}` (an agent: `jobs`, `copy`, and `torrent` if it takes `kind: "torrent"`) |
| `ack` | both | `{id}` |
| `error` | both | `{re: <msg id>, code, message}` |

### Pairing

QR shown by the agent:

```
adm-pair:1?id=<id>&pk=<ed25519 pk b64url>&lan=<ip:port>&relay=<wss url>&code=<6 digits>
```

| Type | Dir | Body |
|---|---|---|
| `pair.request` | M→A | `{pk, name, code}`; encrypted to the agent's pk from the QR. Resent unchanged (same id and seq) on every connection until answered. |
| `pair.accept` | A→M | `{name}`, after the user confirms on the phone. |
| `pair.reject` | A→M | `{reason}` |
| `pair.revoke` | both | `{}`; the receiver forgets the sender. |

The code is single-use and valid 5 minutes.

#### The other way round: QR shown by the manager

A computer cannot scan, so the manager can show a QR for the phone to scan
instead (`internal/remote/join.go`):

```
adm-join:1?id=<id>&pk=<ed25519 pk b64url>&lan=<ip:port>[,<ip:port>…]&relay=<wss url>&token=<relay token>&secret=<one-time>&name=<host>
```

The phone makes a pairing code and its `adm-pair` link as above, remembers the
manager's id, and hands the link over with the secret, either way:

- LAN: `POST http://<lan>/adm/join` `{secret, link}` → `200 {ok, name}` or
  `403 {ok: false, error}`. The manager listens there only while the QR is
  shown (5 minutes at most, closed once used).
- Relay: an envelope `pair.offer` `{secret, link}` to the manager's id,
  carrying `pk` like `pair.request`; the link's key must be the sender's.

The secret is single use. The manager then pairs with the link as if pasted
(`pair.request`), and the phone accepts without asking, since the request comes
from the manager it scanned. A phone with no relay set takes the QR's.
Any app may open an `adm-join:` link (the camera, Lens): the Android agent
registers the scheme.

The relay keeps one connection per identity (the newest wins), so the manager
keeps one connection per relay for all its phones.

### Jobs

A job is one download on the phone. `job_id` is chosen by the **manager** (uuid4),
so a resend after a lost ack cannot create a duplicate.

| Type | Dir | Body |
|---|---|---|
| `job.add` | M→A | see below |
| `job.accepted` | A→M | `{job_id}` |
| `job.rejected` | A→M | `{job_id, code, message}` |
| `job.state` | A→M* | full job record (§7) on any status change |
| `job.progress` | A→M* | `{job_id, done, total, speed, eta, conns}`, **eph**, ≤1/s per active job |
| `job.removed` | A→M* | `{job_id}` |

\* sent to **every** paired manager, not only the one that added the job.

`job.add` body:

```json
{
  "job_id": "uuid",
  "url": "https://…",
  "mirrors": ["https://…"],
  "headers": { "Cookie": "…", "Referer": "…", "User-Agent": "…" },
  "page": "https://page-the-link-was-on",
  "name": "file.iso",
  "folder": "Download/ADM",
  "size": 123456789,
  "sha256": null,
  "start": true,
  "queue": null,
  "speed_limit": 0,
  "conns": 8
}
```

A torrent (a `magnet:` link or a `.torrent` link, fetched with `headers`) adds
`"kind": "torrent"` and, when only some of its files are wanted, `"files"`: their
paths in the torrent as the desktop's engine lists them (`Show/s1/e1.mkv`; the
torrent's name first when it has a folder). Absent means all of them. The agent
gets the metadata itself, so this works while it is offline. It stops at 100%,
without seeding.

Maps onto the fork's `start-headless-download`: `url`+`headers`+`page` →
`downloadSource`, `name`, `folder`, `queue`→`queueId`, `start`→`startDownload`.

### Commands

All M→A, answered by `job.state` (or `error`). Applied in arrival order across all
managers: last command wins.

| Type | Body |
|---|---|
| `cmd.pause` / `cmd.resume` | `{job_ids}` |
| `cmd.cancel` | `{job_ids, delete_file: bool}` |
| `cmd.remove` | `{job_ids}` (file kept) |
| `cmd.limit` | `{job_id \| null, bytes_per_s}` (`null` = agent-wide) |
| `cmd.reorder` | `{job_id, position}` |
| `cmd.parallel` | `{max}` |
| `cmd.refresh` | `{job_id, url, headers}`: new link, resume from current offset |

### Sync

| Type | Dir | Body |
|---|---|---|
| `sync.request` | M→A | `{since_rev}` (0 = everything) |
| `sync.snapshot` | A→M | `{rev, jobs: [job record], agent: {free_bytes, folders, parallel, limit, network}}` |

The agent keeps a `rev` counter, +1 on every job change. A manager sends
`sync.request` on every (re)connect; v1 always answers with a full snapshot.

### Copy back (LAN only)

| Type | Dir | Body |
|---|---|---|
| `file.get` | M→A | `{job_id, offset, file?}` |
| `file.chunk` | A→M | `{job_id, file?, offset, data: b64}`, 256 KiB per chunk, **eph** |
| `file.end` | A→M | `{job_id, file?, size, sha256}` |
| `file.done` | M→A | `{job_id, ok}`: lets the agent delete the file if configured |

A torrent's job record lists its `files` (`[{path, size}]`, the chosen ones):
the manager asks for each by `file` (its path) in turn, into a folder of the
torrent's name, and sends `file.done` after the last. A `file` not in the list
is refused with `error {code: "unknown_file"}`.

Refused with `error {code: "lan_only"}` when the link is the relay. Resume by
re-sending `file.get` with the received offset.

## 7. Job record

```json
{
  "job_id": "uuid",
  "added_by": "<manager device id>",
  "name": "file.iso",
  "url": "https://…",
  "folder": "Download/ADM",
  "path": "/storage/emulated/0/Download/ADM/file.iso",
  "status": "queued | waiting_network | active | paused | done | error | cancelled",
  "error": { "code": "http_403", "message": "…" },
  "total": 123456789,
  "done": 1000,
  "speed_limit": 0,
  "position": 3,
  "added_at": 1765400000000,
  "finished_at": null,
  "sha256": null
}
```

A torrent also has `"kind": "torrent"` and `"files": [{"path", "size"}]` (the
chosen files; `total` is their sum, `path` its folder, or its file when it has
one).

## 8. Error codes

| Code | Meaning |
|---|---|
| `not_paired` | Sender unknown. |
| `bad_request` | Malformed body. |
| `unknown_job` | No such `job_id`. |
| `no_space` | Not enough free space for `size`. |
| `folder` | Folder missing or not writable. |
| `http_<n>` | Origin answered with status *n* (403 → offer *Retry with fresh link*). |
| `network` | Origin unreachable. |
| `lan_only` | Copy back over the relay. |
| `torrent` | The torrent failed (bad metadata, a file error). |
| `files` | None of the chosen files are in the torrent. |
| `unknown_file` | `file.get` for a file the job does not have. |
| `unsupported` | Feature not in this agent (`hello.features` lists what is). |

## 9. Versioning

`v` in the envelope is the protocol major version. New message types or fields are
minor additions: receivers ignore unknown fields and answer unknown types with
`error unsupported`.
