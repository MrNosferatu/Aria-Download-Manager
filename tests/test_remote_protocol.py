"""Envelopes, keys and ordering for the remote agent (aria_download_manager/remote/protocol.py).

    python3 tests/test_remote_protocol.py
"""

from __future__ import annotations

import copy
import json
import os
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))
os.environ["XDG_DATA_HOME"] = tempfile.mkdtemp(prefix="aria-download-manager-test-data-")

from nacl.public import Box, PrivateKey, PublicKey  # noqa: E402

from aria_download_manager.remote import protocol as p  # noqa: E402
from tests.harness import check, summary  # noqa: E402

sys.path.insert(0, str(ROOT / "relay"))
import adm_relay  # noqa: E402


def main() -> int:
    desk, phone, stranger = p.Identity.generate(), p.Identity.generate(), p.Identity.generate()

    # ---- identity ---------------------------------------------------------------
    check("device id matches the relay's", desk.id == adm_relay.device_id(desk.pk))
    path = Path(tempfile.mkdtemp()) / "keys" / "identity.key"
    a = p.Identity.load_or_create(path)
    b = p.Identity.load_or_create(path)
    check("the key is created once and loaded after", a.id == b.id)
    check("the key file is private", (path.stat().st_mode & 0o777) == 0o600, oct(path.stat().st_mode))

    # ---- envelopes ----------------------------------------------------------------
    env = p.seal(desk, phone.pk, "job.add", {"url": "https://x/y.iso"}, seq=1)
    check("the envelope carries no plaintext", "x/y.iso" not in json.dumps(env))
    got = p.open_envelope(phone, desk.pk, env)
    check("the peer opens it", got["type"] == "job.add" and got["body"]["url"] == "https://x/y.iso")

    # Plain crypto_box with the X25519 forms: what Lazysodium does on Android.
    raw = Box(PrivateKey(bytes(phone.box_key)),
              PublicKey(bytes(desk.signing.verify_key.to_curve25519_public_key())))
    plain = json.loads(raw.decrypt(p.unb64(env["box"]), p.unb64(env["nonce"])))
    check("it is a standard crypto_box of the JSON payload", plain["body"]["url"] == "https://x/y.iso")

    def refused(name, mutate, opener=phone, sender=desk):
        bad = copy.deepcopy(env)
        mutate(bad)
        try:
            p.open_envelope(opener, sender.pk, bad)
        except p.ProtocolError:
            check(name, True)
        else:
            check(name, False, "opened")

    refused("a flipped byte is caught", lambda e: e.update(box=p.b64(bytes([p.unb64(e["box"])[0] ^ 1]) + p.unb64(e["box"])[1:])))
    refused("a rewritten seq is caught", lambda e: e.update(seq=2))
    refused("a rewritten id is caught", lambda e: e.update(id="other"))
    refused("ephemeral cannot be switched on", lambda e: e.update(eph=True))
    refused("another device cannot open it", lambda e: None, opener=stranger)
    forged = p.seal(stranger, phone.pk, "job.add", {}, seq=1)
    forged["from"] = desk.id
    try:
        p.open_envelope(phone, desk.pk, forged)
        check("a stranger cannot pose as the desktop", False)
    except p.ProtocolError:
        check("a stranger cannot pose as the desktop", True)

    # ---- channel: order, acks, dedupe ---------------------------------------------
    tx, rx = p.Channel(desk, phone.pk), p.Channel(phone, desk.pk)
    e1, e2, e3 = (tx.send("cmd.pause", {"n": i}) for i in (1, 2, 3))
    check("unacked messages are kept for resending", [e["id"] for e in tx.resend()] == [e1["id"], e2["id"], e3["id"]])

    ready, acks = rx.receive(e2)
    check("out of order: held back, still acked", ready == [] and len(acks) == 1)
    ready, acks = rx.receive(e1)
    check("the gap filled: both delivered in order", [r["body"]["n"] for r in ready] == [1, 2])
    ready, _ = rx.receive(e1)
    check("a resend is ignored", ready == [])
    for ack in acks:
        tx.receive(ack)
    check("an ack clears the sender's copy", e1["id"] not in tx.unacked and e3["id"] in tx.unacked)

    tick = tx.send("job.progress", {"done": 5}, eph=True)
    ready, acks = rx.receive(tick)
    check("ephemeral: delivered at once, no seq, no ack, not kept",
          ready and ready[0]["body"]["done"] == 5 and acks == [] and "seq" not in tick
          and tick["id"] not in tx.unacked)

    e5 = tx.send("cmd.resume", {"n": 5})
    rx.receive(e5)  # seq 4 (e3) missing
    check("a gap is not stalled at once", not rx.stalled())
    check("but is after the timeout", rx.stalled(now=10**12))
    ready = rx.skip_gap()
    check("skipping the gap delivers what was held", [r["body"]["n"] for r in ready] == [5] and not rx.stalled())
    ready, _ = rx.receive(e3)
    check("the late one is then treated as old", ready == [])

    # ---- persistence ----------------------------------------------------------------
    saved = json.loads(json.dumps(tx.to_dict()))
    tx2 = p.Channel.from_dict(desk, saved)
    check("seq and unacked survive a restart",
          tx2.out_seq == tx.out_seq and set(tx2.unacked) == set(tx.unacked))
    nxt = tx2.send("cmd.pause", {"n": 6})
    ready, _ = rx.receive(nxt)
    check("and the peer accepts what comes next", [r["body"]["n"] for r in ready] == [6])
    rx2 = p.Channel.from_dict(phone, json.loads(json.dumps(rx.to_dict())))
    ready, _ = rx2.receive(nxt)
    check("seen ids survive a restart too", ready == [])
    return summary()


if __name__ == "__main__":
    sys.exit(main())
