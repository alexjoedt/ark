# 0057: Every reader takes zstd windows up to 8 MiB

Status: accepted
Date: 2026-12-08

## Context

The decoder of a lock, a manifest or an index object clamped the zstd window to the object's maximum
(0052), because the library bounds the window by its output limit. A lock sealed from a frame with a
128 KiB window, or a manifest from one with 2 or 8 MiB, was `ErrUnsupportedFormat`, and a refused
lock is never stale. A streaming encoder that doesn't pledge the size writes such frames, and the
format page let a writer use windows up to 8 MiB while it said ark reads up to 512 MiB. The freeze
makes the window a reader takes permanent.

## Decision

Every reader takes zstd windows up to 8 MiB, the size RFC 8878 asks of every decoder and the most a
writer uses, and refuses a larger one. The decompressed output of a lock, a manifest or an index
object is held to the object's maximum separately: a frame that decodes to more is
`ErrUnsupportedFormat`, whatever its window.

- Not the window clamped to the maximum, because a writer without a pledged size would then store
  a lock no reader opens.
- Not 512 MiB, because a reader would allocate that much per open decoder for a window no writer
  needs.

## Consequences

The page states one window bound for every object and drops the 512 MiB claim. The decoders of a
lock, a manifest, `features` and the key stop once their output passes their maximum, a block at
most past it, instead of at 8 MiB, so a frame is refused as soon as it holds more than its object
may; a planted frame costs the decoder its declared window as an allocation, not that much decoding.
Pinned by `TestCappedObjectsTakeEveryWindowUpTo8MiB` and
`TestCodecRefusesAFrameThatAuthenticatesAndDoesNotDecode`.
