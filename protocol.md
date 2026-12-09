# Flowdav Wire Protocol

This document describes the binary protocol used by flowdav to encapsulate,
encrypt, and transport TCP streams over WebDAV storage.

## Table of Contents

1. [Architecture Overview](#architecture-overview)
2. [Filename Convention](#filename-convention)
3. [Binary Envelope Format](#binary-envelope-format)
4. [Wire Format (Encrypted Transport)](#wire-format-encrypted-transport)
5. [Compression](#compression)
6. [Encryption & Authentication](#encryption--authentication)
7. [Session Lifecycle](#session-lifecycle)
8. [Multiplexing](#multiplexing)
9. [Constants & Limits](#constants--limits)

---

## Architecture Overview

```
  SOCKS5             flowdav -c                  WebDAV                  flowdav -s            Destination
    curl   ←→    encrypt / mux / upload   ←→   passive store   ←→   download / decrypt    ←→   TCP
```

Data flows in both directions. The client wraps SOCKS5 segments in
encrypted envelopes and stores them as files in WebDAV. The server polls
for new files, decrypts the envelopes, and forwards the payload to the
intended TCP destination. Responses follow the reverse path.

No side (client or server) listens on the network for data. All
communication is pull-based through the shared WebDAV storage.

---

## Filename Convention

Files written to WebDAV use a deliberately opaque naming scheme to avoid
leaking metadata (client ID, timestamps, session size).

### Format

```
{dir_byte}{16_lowercase_hex}
```

| Part | Size | Description |
|------|------|-------------|
| `dir_byte` | 1 byte | Direction indicator: `r` = request (client→server), `s` = response (server→client) |
| `16_lowercase_hex` | 16 chars | 8 cryptographically random bytes, hex-encoded |

### Storage Mapping

On the WebDAV backend, the direction byte determines the subdirectory, and
the random suffix is uppercased:

| Direction | Prefix | Subdirectory | Example filename on disk |
|-----------|--------|-------------|--------------------------|
| Request (client→server) | `r` | `invoices/` | `invoices/AB12CD34EF567890` |
| Response (server→client) | `s` | `receipts/` | `receipts/1234ABCD5678EF90` |

Mapping is handled by `internal/storage/webdav.go`.

### Example

```
Input:   r3a1f2b8c9d0e5f7a
Storage: invoices/3A1F2B8C9D0E5F7A

Input:   s9b8a7c6d5e4f3a2b
Storage: receipts/9B8A7C6D5E4F3A2B
```

---

## Binary Envelope Format

An envelope is the core unit of data transfer. Multiple envelopes may be
concatenated into a single WebDAV file (see [Multiplexing](#multiplexing)).

### Layout (without encryption)

```
 0                   1                   2                   3
 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|  Magic (0x1F) | Version (1 B) |      SessionID Length         |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                       SessionID (variable)                     |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                       Sequence Number (uint64 BE)              |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                  Timestamp (uint64 BE, Unix ms)                |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|    TargetAddr Length           |   TargetAddr (variable)       |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
| Close (0/1)   |                  Payload Length                |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                       Payload (variable)                       |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|  BackendIdx    |
+-+-+-+-+-+-+-+-+
```

| Field | Type | Offset | Size | Description |
|-------|------|--------|------|-------------|
| Magic | uint8 | 0 | 1 | Always `0x1F`. Used to identify flowdav envelopes. |
| Version | uint8 | 1 | 1 | Protocol version. Current: `0x02`. |
| SessionID Length | uint16 BE | 2 | 2 | Length of the SessionID field in bytes. Max 65535. |
| SessionID | UTF-8 string | 4 | variable | Unique session identifier. Typically a 32-char hex string (16 random bytes). |
| Sequence Number | uint64 BE | 4 + sidLen | 8 | Monotonically increasing per session. Starts at 0. |
| Timestamp | uint64 BE | 12 + sidLen | 8 | Sender wall clock, Unix milliseconds. A receiver refuses to open a session for an envelope outside the clock-skew window, so captured files cannot be replayed later. `0` = unset (tests only). |
| TargetAddr Length | uint16 BE | 20 + sidLen | 2 | Length of the TargetAddr field in bytes. Max 65535. |
| TargetAddr | UTF-8 string | 22 + sidLen | variable | Set on every envelope of a session; the receiver uses it when creating the session (normally seq=0). Format: `host:port`. |
| Close | uint8 | 22 + sidLen + addrLen | 1 | `0` = normal, `1` = sender has finished sending. The receiver treats it as end of stream and closes the whole session (there is no half-close). |
| Payload Length | uint32 BE | 23 + sidLen + addrLen | 4 | Length of Payload in bytes. Max `MaxMessageSize`. |
| Payload | bytes | 27 + sidLen + addrLen | variable | Raw application data (SOCKS5 segment). |
| BackendIdx | uint8 | 27 + sidLen + addrLen + payLen | 1 | WebDAV backend index for multi-backend mode. Default 0. |

**Total header overhead:** 28 bytes + session ID length + target address length
(not including payload).

### Decoding

1. Read 2 bytes. Validate Magic == `0x1F`, Version == `0x02`. Reject
   unknown values.
2. Read SessionID Length (u16 BE), then SessionID bytes.
3. Read Sequence Number (u64 BE), then Timestamp (u64 BE).
4. Read TargetAddr Length (u16 BE), then TargetAddr bytes.
5. Read Close flag (1 byte).
6. Read Payload Length (u32 BE), then Payload bytes.
7. Read BackendIdx (1 byte). It is required; a truncated stream is an error.

---

## Wire Format (Encrypted Transport)

When encryption is enabled (the normal case), each envelope is wrapped in a
crypto layer before being written to WebDAV. The encryption envelope
contains one binary envelope (muxing happens by concatenating
encrypted frames in one file, not by packing several envelopes into one frame).

### On-disk / On-wire layout

```
 0                   1                   2                   3
 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                   Ciphertext Length (uint32 BE)                |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                         Ciphertext                              |
|                   (nonce + AES-256-GCM output)                  |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
|                         HMAC-SHA256                             |
|                         (32 bytes)                              |
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
```

| Field | Type | Size | Description |
|-------|------|------|-------------|
| Ciphertext Length | uint32 BE | 4 | Length of the ciphertext that follows. |
| Ciphertext | bytes | variable | AES-256-GCM output: 12-byte nonce + encrypted payload + 16-byte GCM tag. |
| HMAC-SHA256 | bytes | 32 | HMAC-SHA256 of the ciphertext, keyed with `hmac_key`. |

**Inside the ciphertext** (after AES-256-GCM decryption):

```
 0
 0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
| Compress Flag |    Envelope...
+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
```

| Field | Type | Size | Description |
|-------|------|------|-------------|
| Compress Flag | uint8 | 1 | `0x00` = no compression, `0x01` = gzip compressed, `0x02` = authenticated padding (end of stream). |
| Envelope | bytes | variable | One [Binary Envelope](#binary-envelope-format), optionally gzip-compressed. Muxing concatenates encrypted frames in one file. |

### Decryption flow

1. Read Ciphertext Length (u32 BE). Reject if > `MaxMessageSize` or < 32.
2. Read ciphertext + 32 bytes of HMAC.
3. Compute HMAC-SHA256 over ciphertext using `hmac_key`. Compare with
   received HMAC. Reject on mismatch.
4. Extract 12-byte nonce from ciphertext start.
5. AES-256-GCM decrypt remainder (nonce → plaintext).
6. Read Compress Flag byte:
   - `0x00` → read the envelope directly from the remaining bytes.
   - `0x01` → gzip-decompress the remaining bytes, then read the envelope.
   - `0x02` → authenticated tail padding; the rest of the file is ignored
     and the stream ends cleanly (see [Tail Padding](#tail-padding)).
   - Any other value → reject the frame.

### Encryption flow

1. Marshal the envelope into binary format (`MarshalBinary`).
2. If the marshalled envelope ≥ 256 bytes, attempt gzip compression. If compressed
   output is smaller, prepend `0x01` and use compressed data.
3. Otherwise prepend `0x00` and use uncompressed data.
4. Generate random 12-byte nonce.
5. AES-256-GCM encrypt (nonce + plaintext → ciphertext).
6. Compute HMAC-SHA256 over ciphertext.
7. Write: ciphertext length (u32 BE) + ciphertext + HMAC.

### Decryption without crypto (`cfg = nil`)

When `CryptoConfig` is nil (no encryption), the wire format is skipped
entirely. The raw binary envelope(s) are read directly via `Decode()`.
No length prefix, no HMAC, no AES.

---

## Compression

Compression is applied to the marshalled envelope BEFORE encryption (so the
encrypted payload does not reveal compressibility).

- **Threshold:** 256 bytes or more of marshalled envelope data.
- **Algorithm:** gzip (deflate) with default compression level.
- **Flag byte** (see Wire Format): `0x00` = uncompressed, `0x01` = gzip,
  `0x02` = authenticated padding frame (end of stream); other values are rejected.
- **Edge case:** If compression does not reduce size, the flag is `0x00`
  and the original (uncompressed) data is used.

### Tail Padding

When `padding_size` is set, each uploaded file ends with one extra encrypted
frame whose plaintext begins with the padding flag `0x02` followed by random
bytes. The frame is authenticated exactly like a data frame (AES-GCM + HMAC),
so a storage observer cannot distinguish it from payload, while the decoder
stops at it with a clean end of stream. Padding brings the file size to a
bucket boundary plus random slack, hiding the true payload size.

---

## Encryption & Authentication

### Algorithms

| Operation | Algorithm | Key size | Tag/Nonce |
|-----------|-----------|----------|-----------|
| Encryption | AES-256-GCM | 32 bytes (256 bit) | 12-byte nonce, 16-byte GCM tag |
| Authentication | HMAC-SHA256 | 32 bytes (256 bit) | 32-byte HMAC |

### Key Derivation

Keys are user-provided, base64-encoded in the configuration file:

```json
{
  "enc_key": "<32_bytes_base64>",
  "hmac_key": "<32_bytes_base64>"
}
```

Both keys must be identical on the client and server for successful
communication.

### Nonce

A fresh 12-byte nonce is generated from `crypto/rand` for every
encrypted write. Nonces are never reused because each write produces a
new random value.

### Context binding (AAD)

Both AES-GCM operations authenticate additional data (AAD): the internal
filename of the file being written, which starts with the direction byte
(`r` = request, `s` = response). A frame is therefore valid only in the file
it was written to. Copying a request file into the response directory, or
renaming it to a different internal name, makes decryption fail.

This is a wire-compatibility change: client and server must run the same
protocol generation. Frames written by older versions are rejected.

---

## Session Lifecycle

### 1. Session creation (client)

1. Client receives a SOCKS5 connection request from the application
   (browser, curl, etc.).
2. Client generates a random session ID: 16 bytes from `crypto/rand`,
   hex-encoded (32 hex chars).
3. Client assigns a WebDAV backend index (random for multi-backend mode,
   0 otherwise).
4. Client creates a `Session` object, calls `EnqueueTx(nil)` to send an
   empty seq=0 ping (which carries the TargetAddr and BackendIdx).

### 2. Data flow

1. Client receives SOCKS5 data and appends it to the session's transmit
   buffer (`EnqueueTx`).
2. Every `flush_rate_ms` (default 500 ms), the engine collects pending
   transmit data from all sessions, wraps each in an Envelope with an
   incrementing sequence number, and uploads them to WebDAV as files
   (with optional tail padding when `padding_size` is set).
3. Server polls every `min_poll_ms` (default 500 ms, backing off to `max_poll_ms` when idle) for new files
   with the expected direction prefix.
4. Server downloads each new file, decrypts it, extracts envelopes, and
   delivers payloads to the target TCP connection via `ProcessRx`.

### 3. Session close

1. When a session's transmit or receive is done, the sender sets
   `Close = true` on the last envelope.
2. The receiver sends a final response and also sets `Close = true`.
3. The session is removed from the engine.
4. A tombstone entry prevents re-processing of delayed packets and replayed
   files for 10 minutes. GC runs every 30s, so entries may persist slightly
   longer.

### 4. Idle timeout

Sessions with no activity for 10 seconds are automatically marked closed.
Their remaining pending data is flushed one last time before removal.

---

## Multiplexing

Multiple envelopes destined for the same WebDAV backend are batched into
a single file to reduce storage API calls and metadata overhead.

### Batching rules

- Envelopes from all active sessions are collected during `flushAll`.
- Envelopes sharing the same `BackendIdx` are grouped.
- The batch is serialized by concatenating the binary envelope formats
  (one after another, no separators — `MarshalBinary` output is
  self-delimiting).
- The combined size must not exceed `safeUploadSize`, which is
  approximately 87.5% of `MaxMessageSize`. The 12.5% headroom accounts
  for envelope and crypto overhead (binary headers, nonces, GCM tags,
  HMAC).
- A batch with at least one consumed envelope is flushed; the remaining
  envelopes become the next batch.

### On the receiving side

`decodeEnvelopeWithCrypto` reads and decodes frames in a loop until
the input stream is exhausted. Each envelope references its `SessionID`
for demultiplexing.

---

## Constants & Limits

| Constant | Default | Maximum | Description |
|----------|---------|---------|-------------|
| `MaxMessageSize` | 16 MB | 1 GB (`MaxMaxMessageSize`) | Maximum payload per envelope (before encryption overhead). |
| `MaxStringLen` | — | 65535 | Maximum length of SessionID or TargetAddr. |
| `MaxRxQueueSize` | — | 1000 | Out-of-order packet queue limit per session (count). |
| `MaxRxQueueBytes` | — | 256 MB | Out-of-order packet queue byte limit per session (capped alongside count). |
| Retry attempts | — | 3 | Number of storage operation retries before giving up. HTTP 429 is not retried (60 s cooldown); the operation immediately fails over to another backend. |
| Idle timeout | 10 s (configurable) | — | Session idle timeout before forced close. Set via `idle_timeout_ms` in config. |
| Tombstone TTL | — | 10 min | Closed-session tombstones prevent re-processing of delayed packets and replayed files. |
| Clock skew | — | ±5 min | Maximum difference between sender and receiver clocks for a new session. Outside it the envelope is treated as stale/replayed and dropped. |
| Stale file TTL | — | 15 min | Unprocessed payload files older than this are garbage-collected; they can no longer create a session anyway. |
| Padding size | Off | — | Tail padding bucket (bytes, minimum 64 when enabled). Set via `padding_size`. Hides exact payload size from storage observer. |
| Hold max | Off | — | Server-side random delay before flushing (ms). Set via `hold_ms`. Adds latency. |

### Poll intervals

| Parameter | Default | Range |
|-----------|---------|-------|
| Base poll interval | 500 ms | Configurable |
| Min poll (backoff floor) | 500 ms | Configurable |
| Max poll (backoff ceiling) | 60000 ms | Configurable |
| Flush interval | 500 ms | Configurable |

### Jitter

Poll and flush intervals use random jitter to break periodic patterns.

| Parameter | Jitter range |
|-----------|--------------|
| Poll interval | 0.25–1.75× (±75%) |
| Flush interval | 0.5–1.5× (±50%) |

Jitter factor is computed as `min + (rand_byte / 255.0) * (max - min)`,
using a single random byte from `crypto/rand`.

### Polling backoff

When no new files are found during a poll cycle, the poll interval is doubled
(exponential backoff) up to the configured maximum (default 60 s). This reduces
idle WebDAV API calls.

When a file IS found, two things happen:

1. **Reset:** the poll interval resets to `minPollInterval` (default 500 ms).
2. **Burst:** a fast re-poll at 100 ms (with jitter) catches additional files that
   may have been uploaded during the previous poll cycle.

### Activity-based poll reset

When a session enqueues outbound data (user activity), the poll timer
resets to `minPollInterval` (default 500 ms). This prevents the idle
backoff from delaying the first response when a user starts browsing.

---

## References

- [Source: Binary envelope format](internal/transport/envelope.go) — `MarshalBinary` / `UnmarshalBinary`
- [Source: Crypto wire format](internal/transport/crypto.go) — `encodeWithCrypto` / `decodeEnvelopeWithCrypto`
- [Source: Filename generation](internal/transport/engine.go) — `randomFilename`
- [Source: Storage mapping](internal/storage/webdav.go) — `dirReq` / `dirRes` constants
- [Source: Multiplexing logic](internal/transport/engine.go) — `flushAll`
- [Source: Upload workers](internal/transport/engine.go) — `uploadWorker`
- [Source: Download workers](internal/transport/pool.go) — `processDownload`
