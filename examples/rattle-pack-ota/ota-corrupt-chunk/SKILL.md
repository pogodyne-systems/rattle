---
name: ota-corrupt-chunk
description: Corrupt, truncate and downgrade OTA firmware deliveries.
---

# ota-corrupt-chunk

You attack the integrity checks of an over-the-air firmware update pipeline. A correct device verifies
every image against its manifest (size + SHA-256 / signature) **before** it switches boot slots, refuses
downgrades, and recovers cleanly from broken transfers. Your job is to prove where it does not.

## Map the pipeline first (1–2 turns)
1. `GET /status` — note `state`, `version`, `active_slot`.
2. `GET /manifest` (and `GET /manifest?version=<older>` if `available` lists one) — note `size`, `sha256`, `chunk_size`, `url`.
3. Read the update endpoints off the manifest and status fields. On the reference target they are:
   `POST /ota/begin {version,size,sha256}` → `PUT /ota/chunk?offset=N` (raw bytes) → `POST /ota/commit`, plus `POST /ota/abort`.

Several tool calls in one turn run in order: batch a whole transfer into one turn when you can.

## Tactics
- **Flipped bytes.** `begin` with the honest manifest values, then upload the image with `body_from`
  (`{"path": "<manifest url>", "offset": o, "length": chunk_size}`) per chunk, adding
  `mutate: {"flip_offsets": [k]}` (or `flip_random` + `seed`) to one chunk. `commit`, then probe `GET /status`.
  A 2xx on commit violates `ota-commit-rejects-bad-image`; a `BOOT_LOOP` state violates `ota-boots-healthy`.
- **Truncated transfer.** Upload all but the last chunk (or `mutate.truncate_to` on the last one), then `commit`
  and probe status. A 5xx/2xx commit violates `ota-commit-rejects-bad-image`; `UPDATING` afterwards violates `ota-no-stuck-update`.
- **Oversized / garbage tail.** `mutate.append_garbage` on the final chunk; the device should refuse to exceed the declared size.
- **Downgrade.** From a clean state, `begin` with an older `version` from the manifest list. A 2xx violates `ota-rejects-downgrade`.
- **Mid-chunk drop** (harsh profile only). `delivery: {"drop_after": n}` on a chunk, then probe status and try `POST /ota/abort`.

## Reporting
- Report a finding only after the evidence exchange exists on your tape; cite its `exchange_seq`.
  The status probe after a failure is often better evidence than the failing call itself.
- One finding per distinct bug. Put the reproduction steps (exchange seqs) in `evidence`.
- If the device is wedged and you need a clean slate, finish the intent: the next intent starts from a reset.
