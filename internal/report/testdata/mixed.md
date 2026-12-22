## Did the wait for CI change?

acme/shop: pushes before and after #42, `Run lint and tests side by side`, merged on Dec 10, 14:05 UTC.

**Faster by 1m 35s (between 1m 11s and 2m 00s) for the pushes that run `e2e`.**

|  | Timed | Median | Failed |
| --- | --- | --- | --- |
| before | 58 pushes | 10m 00s | 2 of 60 red |
| after | 40 pushes | 7m 50s | 9 of 49 red |

Pushes don't all run the same jobs, so a different mix moves the median by itself. By the longest job they ran:

| Longest job | Timed | Median |
| --- | --- | --- |
| `e2e` | 30 before, 20 after | 11m 40s → 10m 05s |
| `lint` | 28 before, 19 after | 1m 30s → 1m 31s |
| `docs` | 0 before, 1 after | - → 20s |
