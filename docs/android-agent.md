# Android agent: what the AB Download Manager fork must do

The desktop side, the relay and a reference agent are done and tested
(`tests/test_remote.py` runs all three). This is the checklist for the phone,
against the fork's code. Wire protocol: [protocol/remote-agent.md](protocol/remote-agent.md).
Reference implementation, message by message: [`tests/fake_agent.py`](../tests/fake_agent.py).

## New module: `android/app/.../remote/`

| Piece | Notes |
|---|---|
| **Identity** | Ed25519 key pair, created once, stored in app-private storage (EncryptedSharedPreferences or a 0600 file). Device id = `base32(blake2b(pk, 10 bytes))`, lowercase, no padding. |
| **Crypto** | Lazysodium-android (`com.goterl:lazysodium-android` + JNA): `crypto_sign_ed25519_pk_to_curve25519` / `_sk_to_curve25519`, `crypto_box_easy` / `crypto_box_open_easy`, 24-byte random nonce. Payload = UTF-8 JSON, routing fields repeated inside and checked on open (§3). |
| **Channel** | Per paired manager: out seq, in seq, unacked messages, last 4096 seen ids. Persist across restarts (Room or a JSON file). Same logic as `aria_download_manager/remote/protocol.py` `Channel`. |
| **LAN server** | WebSocket server on port 7339, path `/adm` (Ktor server, already a dependency of the fork's `integration/server`). Frames `{"t":"env","env":{…}}`. |
| **Discovery** | Register NSD service `_adm-agent._tcp` with TXT `id=<device id>`. Send the current `lan` (ip:port) in every `hello`. |
| **Relay client** | OkHttp/Ktor WebSocket to the relay URL: challenge → `auth` (sign the nonce with Ed25519) → `watch` not needed on the phone. Reconnect with backoff; on connect resend every channel's unacked messages. Send `del` for each envelope handled. |
| **Pairing screen** | Settings → "Pair with a computer": shows the QR and the text link `adm-pair:1?id=…&pk=…&lan=…&relay=…&token=…&code=…&name=…` (pk is url-safe base64 without padding). 6-digit code, single use, 5 minutes. On `pair.request` with a valid `pk` field and code: ask the user to confirm, then `pair.accept {name}`. List of paired computers with "Unpair" (`pair.revoke`). |
| **Relay settings** | Relay URL and optional token, entered once on the phone; they travel to each computer inside the pairing link. |

## Jobs: mapping onto the fork

| Message | Fork side |
|---|---|
| `job.add` | Build `NewDownloadItemProps` (link, headers incl. Cookie/Referer/User-Agent, name, folder) → `DownloadSystem.addDownload(...)`, as `IntegrationHandler.addDownload` does for the browser API. Keep a table `job_id ↔ download id` (+ `added_by`). Reply `job.accepted`, or `job.rejected` (`no_space`, `folder`, `bad_request`). Already known `job_id` → `job.accepted` again, never a second download. |
| `job.state` | Subscribe to `DownloadSystem.downloadEvents`; on any status change of a mapped download, send the full record (§7) to **every** paired manager. Status: queued / waiting_network / active / paused / done / error / cancelled. |
| `job.progress` | Ephemeral, ≤ 1/s per active job, to every manager: done, total, speed, eta, conns. |
| `cmd.pause` / `cmd.resume` | `DownloadSystem.manualPause` / `userManualResume`. |
| `cmd.cancel` | Stop; with `delete_file` remove the partial file; state `cancelled` (or keep `done`). |
| `cmd.remove` | `DownloadSystem.removeDownload(id, alsoRemoveFile = false)` → `job.removed` to every manager. |
| `cmd.refresh` | Update the download's link and headers, resume from the current offset. |
| `cmd.limit`, `cmd.parallel` | The fork's per-download / global speed limit and queue size. |
| `sync.request` | `sync.snapshot {rev, jobs:[records], agent:{free_bytes, folders, network}}`, ephemeral. |
| `file.get` (LAN only) | Stream the finished file as `file.chunk` (256 KiB, base64, ephemeral) from `offset`, then `file.end {size, sha256}`. Over the relay: `error {code:"lan_only"}`. |
| `file.done` | If "delete after copying" is on and `ok`: delete the file and the download. |

## Android specifics

- Run the LAN server and relay client inside the existing foreground `DownloadSystemService`
  (already `START_STICKY`), so they live as long as downloads do. Ask for the battery
  optimisation exemption from the pairing screen.
- "Wi-Fi only" setting → status `waiting_network` while on mobile data.
- Network change (`ConnectivityManager.NetworkCallback`): re-register NSD, send `hello`
  with the new `lan` to connected managers.
- Never log cookies or headers.

## Done when

`tests/fake_agent.py` can be swapped for the phone: pair with the link, send from the
browser, pause/resume/cancel from the desktop, phone offline → job waits on the relay →
starts when the phone is back, copy back on the LAN.
