# Android agent

The phone's side of phone downloads lives in the AB Download Manager fork
(`AB-Download-Manager-Actions`, branch `remote-agent`):

| Where | What |
|---|---|
| `android/app/.../remote/RemoteProtocol.kt` | Keys, device id, sealed envelopes, `Channel` (seq, acks, dedupe): a port of `aria_download_manager/remote/protocol.py`, on libsodium through Lazysodium. |
| `android/app/.../remote/RemoteTransports.kt` | LAN server (Ktor, `ws://phone:7339/adm`) and the relay client (OkHttp, challenge → signed auth, reconnects with backoff). |
| `android/app/.../remote/RemoteAgent.kt` | Pairing, every message of [the protocol](protocol/remote-agent.md), jobs mapped onto ABDM downloads, copy back. |
| `android/app/.../remote/RemoteStore.kt` | `files/remote/state.json` (settings, paired computers with their channels, jobs) and `identity.key`. |
| `android/app/.../pages/computers/ComputersPage.kt` | Settings → *Computers*: on/off, name, pairing link (Share / Copy, 5-minute code, Accept / Refuse), paired computers with Unpair, relay address and token, delete after copying. |

The download service stays up while the agent is on and paired
(*Waiting for downloads from computers*), and starts on boot then.

## How it behaves

- **Jobs** become ordinary ABDM downloads in the main queue, with the browser's
  cookies, referer and user agent. Their state is reported once a second to every
  paired computer (`job.state` on a change, `job.progress` while running).
  Removing a download on the phone removes it on the computers too.
- **Statuses:** active, queued (waiting in ABDM's queue), paused, done, error
  (`http_<n>`, `no_space`, `network`), cancelled.
- **Durability:** a message is sent only once the state that numbered it is
  saved, and acked only once handled and saved, so killing the app loses nothing.
  A gap in a computer's sequence is given up after 30 s.
- **Folder:** relative to ABDM's download folder; `..` is refused.
- **Torrents** (`android/app/.../torrent/`): a downloader type of their own
  beside HTTP and HLS, on libtorrent (libtorrent4j). The metadata comes from the
  magnet's peers or the `.torrent` link (with the browser's cookies), the files
  are the ones chosen in the desktop's dialog, and it stops at 100% without
  seeding. The session runs only while a torrent does. Torrents arrive only from
  computers: the phone's own add and edit screens do not offer them. Copy back
  brings the chosen files, in the torrent's folder.

Not done (the computers are told `unsupported`): the phone-wide speed limit
(`cmd.limit` without a job), `cmd.parallel`, `cmd.reorder`, mDNS discovery (the
computers use the address from the pairing link and from `hello`), and a Wi-Fi-only
switch (ABDM's own download actions cover it).

## Testing it

`tests/android/run.sh` runs the whole thing against the app in an emulator: the
manager, a relay and a web server on this machine, pairing through the app's UI,
then a cookie download, a 403, pause and resume, copy back, the network gone (relay
only), the phone off (held on the relay), unpairing. See the top of the script.
