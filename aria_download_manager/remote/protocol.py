"""Envelopes, keys and per-peer ordering for the remote agent.

docs/protocol/remote-agent.md §2, §3. Transport-agnostic: the same envelopes go
over the LAN socket and through the relay. Needs PyNaCl (libsodium), the same
primitives the Android agent uses through Lazysodium.
"""

from __future__ import annotations

import base64
import hashlib
import json
import os
import time
import uuid
from collections import deque
from pathlib import Path
from typing import Any

from nacl.exceptions import CryptoError
from nacl.public import Box, PrivateKey, PublicKey
from nacl.signing import SigningKey, VerifyKey

VERSION = 1
SEEN_LIMIT = 4096
#: A gap in seq older than this asks for a resync (sync.request).
GAP_TIMEOUT = 30.0


class ProtocolError(Exception):
    """An envelope that cannot be trusted or read."""


def b64(data: bytes) -> str:
    return base64.b64encode(data).decode()


def unb64(text: str) -> bytes:
    return base64.b64decode(text)


def device_id(pk: bytes) -> str:
    """base32(blake2b(pk, 10 bytes)), lowercase, no padding: 16 characters."""
    digest = hashlib.blake2b(pk, digest_size=10).digest()
    return base64.b32encode(digest).decode().lower().rstrip("=")


# ---------------------------------------------------------------- identity
class Identity:
    """This device's long-term Ed25519 key, and its X25519 form for boxes."""

    def __init__(self, key: SigningKey):
        self.signing = key
        self.pk = bytes(key.verify_key)
        self.id = device_id(self.pk)
        self.box_key: PrivateKey = key.to_curve25519_private_key()

    @classmethod
    def generate(cls) -> "Identity":
        return cls(SigningKey.generate())

    @classmethod
    def load_or_create(cls, path: Path) -> "Identity":
        """The key lives in a 0600 file of 32 raw seed bytes."""
        path = Path(path)
        if path.is_file():
            seed = path.read_bytes()
            if len(seed) != 32:
                raise ProtocolError(f"{path}: not a 32-byte key")
            return cls(SigningKey(seed))
        path.parent.mkdir(parents=True, exist_ok=True)
        key = SigningKey.generate()
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "wb") as fh:
            fh.write(bytes(key))
        return cls(key)

    def sign(self, data: bytes) -> bytes:
        return self.signing.sign(data).signature

    def box_for(self, peer_pk: bytes) -> Box:
        peer = VerifyKey(peer_pk).to_curve25519_public_key()
        return Box(self.box_key, PublicKey(bytes(peer)))


# ---------------------------------------------------------------- envelopes
def seal(me: Identity, peer_pk: bytes, kind: str, body: dict, *,
         seq: int | None, eph: bool = False, msg_id: str | None = None,
         box: Box | None = None, with_pk: bool = False) -> dict:
    """Encrypt a payload into an envelope for ``peer_pk``.

    The envelope's routing fields (id, seq, eph, from, to) are repeated inside
    the encrypted payload, so a relay that rewrites them is caught on open."""
    msg_id = msg_id or str(uuid.uuid4())
    to = device_id(peer_pk)
    payload = {"type": kind, "ts": int(time.time() * 1000), "body": body,
               "id": msg_id, "seq": seq, "eph": eph, "from": me.id, "to": to}
    nonce = os.urandom(24)
    sealed = (box or me.box_for(peer_pk)).encrypt(
        json.dumps(payload, separators=(",", ":")).encode(), nonce).ciphertext
    env = {"v": VERSION, "from": me.id, "to": to, "id": msg_id, "eph": eph,
           "nonce": b64(nonce), "box": b64(sealed)}
    if seq is not None:
        env["seq"] = seq
    if with_pk:
        # Only pairing needs it: the phone cannot open a box from a key it
        # does not know yet. device_id(pk) must equal "from".
        env["pk"] = b64(me.pk)
    return env


def sender_pk(env: dict) -> bytes | None:
    """The sender's key carried by a pairing envelope, if it matches "from"."""
    try:
        pk = unb64(env["pk"])
    except (KeyError, ValueError, TypeError):
        return None
    return pk if len(pk) == 32 and device_id(pk) == env.get("from") else None


def open_envelope(me: Identity, peer_pk: bytes, env: dict, box: Box | None = None) -> dict:
    """Decrypt and check an envelope from ``peer_pk``; returns the payload."""
    if not isinstance(env, dict) or env.get("v") != VERSION:
        raise ProtocolError("unsupported envelope version")
    if env.get("to") != me.id or env.get("from") != device_id(peer_pk):
        raise ProtocolError("envelope is not between these devices")
    try:
        plain = (box or me.box_for(peer_pk)).decrypt(unb64(env["box"]), unb64(env["nonce"]))
        payload = json.loads(plain)
    except (CryptoError, KeyError, ValueError, TypeError) as exc:
        raise ProtocolError(f"cannot open envelope: {exc}") from None
    for key in ("id", "from", "to"):
        if payload.get(key) != env.get(key):
            raise ProtocolError(f"envelope {key} was altered")
    if payload.get("seq") != env.get("seq") or bool(payload.get("eph")) != bool(env.get("eph")):
        raise ProtocolError("envelope seq/eph was altered")
    if not isinstance(payload.get("type"), str) or not isinstance(payload.get("body"), dict):
        raise ProtocolError("malformed payload")
    return payload


# ---------------------------------------------------------------- channel
class Channel:
    """Ordering, acks and dedupe with one peer (§3), over any transport.

    Its state survives restarts through to_dict()/from_dict(): seq counters and
    unacknowledged messages must outlive the process, or the peer would see
    seq go backwards and lost messages would never be resent."""

    def __init__(self, me: Identity, peer_pk: bytes):
        self.me = me
        self.peer_pk = peer_pk
        self.peer_id = device_id(peer_pk)
        self._box = me.box_for(peer_pk)
        self.out_seq = 0
        self.in_seq = 0          # last seq delivered in order
        self.unacked: dict[str, dict] = {}
        self._held: dict[int, tuple[dict, dict]] = {}
        self._gap_since: float | None = None
        self._seen: deque[str] = deque(maxlen=SEEN_LIMIT)
        self._seen_set: set[str] = set()

    # ---- sending ------------------------------------------------------------
    def send(self, kind: str, body: dict | None = None, *, eph: bool = False,
             with_pk: bool = False) -> dict:
        """An envelope to put on the wire. Non-ephemeral ones are kept until acked."""
        seq = None
        if not eph:
            self.out_seq += 1
            seq = self.out_seq
        env = seal(self.me, self.peer_pk, kind, body or {}, seq=seq, eph=eph, box=self._box,
                   with_pk=with_pk)
        if not eph:
            self.unacked[env["id"]] = env
        return env

    def resend(self) -> list[dict]:
        """Everything not yet acked, oldest first: send again after reconnecting."""
        return sorted(self.unacked.values(), key=lambda e: e.get("seq", 0))

    # ---- receiving ----------------------------------------------------------
    def receive(self, env: dict) -> tuple[list[dict], list[dict]]:
        """Take one envelope off the wire.

        Returns (payloads to act on, in order; envelopes to send back: acks).
        Raises ProtocolError for an envelope that does not check out."""
        payload = open_envelope(self.me, self.peer_pk, env, box=self._box)
        if payload["type"] == "ack":
            self.unacked.pop(str(payload["body"].get("id")), None)
            return [], []
        if payload["eph"]:
            return [payload], []

        ack = self.send("ack", {"id": env["id"]}, eph=True)
        seq = payload["seq"]
        if env["id"] in self._seen_set or not isinstance(seq, int) or seq <= self.in_seq:
            return [], [ack]  # a resend of something already handled
        self._remember(env["id"])
        if seq != self.in_seq + 1:
            self._held[seq] = (env, payload)
            if self._gap_since is None:
                self._gap_since = time.monotonic()
            return [], [ack]

        ready = [payload]
        self.in_seq = seq
        while self.in_seq + 1 in self._held:
            self.in_seq += 1
            ready.append(self._held.pop(self.in_seq)[1])
        self._gap_since = time.monotonic() if self._held else None
        return ready, [ack]

    def stalled(self, now: float | None = None) -> bool:
        """A gap has waited past GAP_TIMEOUT: ask the peer for a resync."""
        if self._gap_since is None:
            return False
        return (now if now is not None else time.monotonic()) - self._gap_since > GAP_TIMEOUT

    def skip_gap(self) -> list[dict]:
        """After a resync: give up on the gap and deliver what was held."""
        ready = [self._held[s][1] for s in sorted(self._held)]
        if self._held:
            self.in_seq = max(self._held)
        self._held.clear()
        self._gap_since = None
        return ready

    def _remember(self, msg_id: str) -> None:
        if len(self._seen) == self._seen.maxlen:
            self._seen_set.discard(self._seen[0])
        self._seen.append(msg_id)
        self._seen_set.add(msg_id)

    # ---- persistence --------------------------------------------------------
    def to_dict(self) -> dict[str, Any]:
        return {"peer_pk": b64(self.peer_pk), "out_seq": self.out_seq, "in_seq": self.in_seq,
                "unacked": list(self.unacked.values()), "seen": list(self._seen)}

    @classmethod
    def from_dict(cls, me: Identity, data: dict) -> "Channel":
        ch = cls(me, unb64(data["peer_pk"]))
        ch.out_seq = int(data.get("out_seq", 0))
        ch.in_seq = int(data.get("in_seq", 0))
        ch.unacked = {e["id"]: e for e in data.get("unacked", [])}
        for msg_id in data.get("seen", []):
            ch._remember(msg_id)
        return ch
