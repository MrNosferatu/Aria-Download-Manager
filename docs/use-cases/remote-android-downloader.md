# Use case: send browser downloads to an Android phone

The desktop captures the download; the phone fetches the bytes and stores them.
The desktop shows progress and controls it. The phone is a headless downloader.

## Actors

| Actor | Role |
|---|---|
| **User** | Browses on the desktop, picks where a download goes. |
| **Extension** | Captures the download (URL, cookies, headers, referrer, filename). Unchanged except a new target. |
| **Manager** (desktop) | Owns the queue and the UI. Forwards remote jobs, mirrors their state. |
| **Android agent** | Fork of AB Download Manager (the user's existing fork). Runs as a foreground service, takes jobs, reports progress, obeys commands. No UI needed beyond pairing and a notification. |
| **Origin server** | The site serving the file. |

## Preconditions

- Phone is paired with the desktop (UC-1).
- The desktop can reach the phone: on the same LAN directly, or remotely (see *Connection*).
- Agent's foreground service is running and exempt from battery optimisation.

## UC-1 Pair the phone

1. User opens *Devices → Add Android device* in the extension/manager UI.
2. Agent shows a QR code: LAN address, remote address, port, one-time pairing code,
   phone public key.
3. User scans or pastes it into the desktop UI.
4. Agent and manager exchange keys; manager stores the device (name, id, key).
5. Device appears as a download target, shown online/offline.

**Exceptions:** code expired → regenerate; addresses unreachable → show which side failed.

## UC-2 Send a captured download to the phone (main flow)

1. User clicks a download link in the desktop browser.
2. Extension captures it as today.
3. The add dialog has a **Target** field: *This computer* (default) / *<Phone name>*.
   A site rule can preselect the phone (as rules already pick VPN per site).
4. User picks the phone and confirms (folder = a phone folder chosen from the agent's list).
5. Manager sends the job to the agent: URL(s), cookies, headers, referrer, user agent,
   filename, split/connections, speed limit, checksum if known.
6. Agent replies *accepted* with its own job id; manager adds a **remote row** to the queue.
7. Agent downloads, streaming progress events to the manager.
8. On completion, agent reports path, size, checksum; manager moves the row to history,
   tagged with the device.

## UC-3 Monitor progress from the desktop

- Remote rows look like local ones: name, size, done, speed, ETA, connections, status,
  plus a device badge.
- Updates arrive as pushed events (≈1/s while active), not polling.
- DankBar widget counts remote downloads in totals, or shows them separately (config).
- Rows show the link in use: *LAN* or *Remote*.
- If the phone goes offline, rows show *Device offline — last seen hh:mm*; they resume
  updating on reconnect (agent resends full state).

## UC-4 Manage downloads from the desktop

| Desktop action | Agent effect |
|---|---|
| Pause / resume | Pause / resume the job. |
| Cancel | Stop; optionally delete partial file. |
| Remove from list | Remove from agent queue; file kept. |
| Change speed limit (per job / global for device) | Applied live. |
| Reorder queue / max parallel | Applied to agent queue. |
| Retry with fresh link | User re-captures in the browser; manager sends new URL + cookies to the same job (resume from offset). |
| Move to this computer | Cancel on phone, re-add locally (restarts unless server supports range). |
| Copy to this computer | Pull the finished file from the phone. **LAN only**; on a remote link it is queued and starts when both are on the same network again. |

Each command gets an ack or an error shown on the row.

## Alternate / exception flows

- **Login-protected or signed URLs:** cookies are forwarded, but some sites bind the
  session or token to the IP. Phone on another network → 403. Agent reports the HTTP
  status; row offers *Retry with fresh link* or *Download here instead*.
- **Link expires mid-download:** same as above; resume with refreshed URL.
- **Phone storage full / folder not writable:** agent rejects at accept time (it knows
  free space and size from a HEAD) or fails with a clear error.
- **Phone on mobile data:** agent policy *Wi-Fi only* holds the job as *Waiting for Wi-Fi*.
- **Android kills the service:** agent persists its queue; on restart it resumes and
  resyncs with the manager.
- **Desktop offline:** agent keeps downloading; events are buffered and replayed when
  the desktop reconnects. This is why the phone is the always-on side.
- **Network changes (LAN ↔ remote):** manager switches link; jobs are unaffected, only
  the control channel reconnects.
- **Torrents / magnets:** out of scope v1 (refuse phone target), unless the agent
  supports them.
- **Streamed video (HLS/DASH via ffmpeg):** out of scope v1, or send the manifest URL if
  the agent can handle it.
- **Downloads VPN (wireproxy):** does not apply on the phone; warn when a site rule says
  VPN and the target is the phone.

## What this needs to build

- **Manager:** device registry, remote job store, a network channel to the agent,
  remote rows in the existing queue/history API, target field in add requests.
- **Extension:** target picker in the add dialog, device badge, site rule "send to device".
- **Agent (AB DM fork):** job intake API, event stream, command handling, pairing,
  foreground service, persisted queue.
- **Protocol:** one authenticated, encrypted channel (e.g. WebSocket over TLS with the
  paired keys). Messages: `job.add`, `job.accepted`, `job.progress`, `job.state`,
  `job.done`, `job.error`, `cmd.pause|resume|cancel|remove|limit|reorder|refresh_url`,
  `device.status`, `device.sync`.

## Connection

- **On the LAN: the phone listens; the desktop dials in.** The phone has more uptime,
  and the manager keeps its rule of opening no listening port.
- **Remote: through a relay on the user's VPS.** Mobile networks block incoming
  connections, so both sides dial **out** to the relay, which pairs them up. One small
  service on the VPS; nothing to install on the phone or desktops (no Tailscale).
- **The relay is blind:** traffic is end-to-end encrypted with the paired keys. Jobs
  carry cookies, so the VPS must never see them. The relay only knows device ids.
- **Auto switch:** the manager tries the LAN first (mDNS / Android NSD, or the last
  known LAN address), else the relay. It re-checks the LAN on network change and moves
  back when the phone is reachable. Jobs are unaffected; only the control channel
  reconnects.
- **Pairing identifies devices, not addresses:** a new IP needs no re-pairing.

## Phone or desktop offline (store-and-forward)

Desktop and phone never need to be online at the same time.

1. Phone unreachable when a job is sent → the desktop puts it in the phone's **mailbox
   on the VPS relay**, encrypted for the phone (the relay cannot read cookies).
2. The row shows *Queued on relay*.
3. When the phone reconnects, it fetches the mailbox, starts the jobs and acks them;
   the relay deletes them. The row moves to *Downloading* once the desktop gets the ack.
4. The other way: phone events (progress, done, errors) for an offline desktop go to that
   desktop's mailbox; the desktop replays them when it comes back.
5. Commands (pause, cancel, …) sent while the phone is away queue the same way, in order.
6. Each job/command has an id, so a duplicate delivery is ignored.
7. Unfetched mail expires after a configurable time (default 7 days); the desktop row
   shows *Expired on relay* with *Resend*.

**Limit:** cookies or signed links may expire while waiting. The phone then reports the
HTTP error and the row offers *Retry with fresh link* (re-capture in the browser).

## Several desktops, one phone

- Each desktop pairs with the phone on its own; the phone keeps a list and can revoke one.
- Each job records the desktop that sent it (shown on the row).
- **Every desktop sees and controls every job** on the phone.
- The phone is the source of truth: it applies commands in the order received and
  broadcasts the new state to all desktops (directly, or via their relay mailbox).
  Two desktops acting at once → last command wins; both see the result.
- *Retry with fresh link* works from any desktop (re-capture there).
- The phone's limits (parallel downloads, global speed) are shared by all desktops.

## Copy back to the desktop

- **LAN only.** Over the relay it is queued and starts when both are on the same network.
- **Automatic:** per-desktop setting *Copy finished files here* (optionally per site
  rule); copies to the desktop that sent the job.
- **On request:** *Copy to this computer* on any finished row, from any desktop.
- *Delete from phone after copy* waits until every desktop with automatic copy on has it.
- Option: delete from the phone after a verified copy (checksum).

## Decisions

| # | Question | Decision |
|---|---|---|
| 1 | Which side listens | Phone on the LAN; both dial out to a VPS relay remotely. |
| 2 | LAN or internet | Both, LAN preferred, automatic switch. |
| 3 | Agent | Fork of AB Download Manager (user's fork, not yet in their repos). |
| 4 | Files back to desktop | LAN only; automatic (setting) and on request. |
| 5 | Topology | One phone, many desktops. |
| 6 | Phone offline at capture | Store-and-forward via encrypted VPS mailbox; no need for both online at once. |
| 7 | Visibility | Every desktop sees and controls every job. |
