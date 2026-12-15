# Relay (VPS)

Lets the desktop manager reach the Android agent away from home, and holds
messages while either is offline. Protocol: [§5](../docs/protocol/remote-agent.md#5-relay).
The relay only routes encrypted envelopes; it cannot read jobs or cookies.

## Install

One static binary, `adm-relay`. Build it from the checkout (Go 1.24+), for
the VPS's architecture:

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o adm-relay ./cmd/adm-relay
```

or take `adm-relay-linux-amd64` / `-arm64` from a `manager-v*` release. Then,
on the VPS:

```bash
sudo install -m 755 adm-relay /usr/local/bin/adm-relay
sudo cp relay/adm-relay.service /etc/systemd/system/
sudo systemctl enable --now adm-relay
```

It listens on `127.0.0.1:7340`. Put TLS in front, e.g. Caddy:

```
relay.example.com {
    reverse_proxy /adm/relay 127.0.0.1:7340
}
```

The relay URL for pairing is then `wss://relay.example.com/adm/relay`.

## Options

Flags, or the environment variables in brackets:

| Flag | Default | |
|---|---|---|
| `--host` (`ADM_RELAY_HOST`) | `127.0.0.1` | Listen address. |
| `--port` (`ADM_RELAY_PORT`) | `7340` | |
| `--db` (`ADM_RELAY_DB`) | `adm-relay.db` | Mailbox (SQLite). |
| `--ttl-days` (`ADM_RELAY_TTL_DAYS`) | `7` | Undelivered mail is dropped after this. |
| `--max-mb` (`ADM_RELAY_MAX_MB`) | `50` | Per-device mailbox size. |
| `--max-messages` (`ADM_RELAY_MAX_MESSAGES`) | `10000` | Per-device mailbox count. |
| `--token` (`ADM_RELAY_TOKEN`) | empty | Shared secret clients must send; keeps strangers off your VPS. |
| `--cert`, `--key` | | Serve TLS directly instead of behind a proxy. |

`GET /healthz` answers `ok`.

## Test

```bash
go test ./internal/relay/
```
