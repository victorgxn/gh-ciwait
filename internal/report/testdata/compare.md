## Did the wait for CI change?

acme/shop: pushes before and after #42, `Run lint and tests side by side`, merged on Dec 10, 14:05 UTC.

**Faster by 2m 08s (between 1m 41s and 2m 30s).**

|  | Timed | Median | Failed |
| --- | --- | --- | --- |
| before | 58 pushes | 10m 00s | 2 of 60 red |
| after | 40 pushes | 7m 50s | 9 of 49 red |

Pushes fail more often since then. If nothing had changed, this many failures would come up 1% of the time.

### No longer runs

- `ci › npm run lint`

### Runs now, and didn't before

- `lint`

### Good to know

- Some of what ran before doesn't run any more. Check that the time saved isn't a check lost.
