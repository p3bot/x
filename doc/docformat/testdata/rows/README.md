# Row fixtures

`canonical.cue` is a row in the encoded form for the schema `status` (enum), `summary` (text), `tags` (list), `related` (relation): it must decode and encode back byte for byte. `unordered.cue` holds the same row written by hand, out of order and with comments; it must encode to `canonical.cue`. Edit both together.
