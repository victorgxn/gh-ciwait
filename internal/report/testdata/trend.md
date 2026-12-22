## What changed speed in the CI of acme/shop

200 pushes, Nov 1 to Dec 22. 7 jobs ran often enough to tell.

### The wait over time

| When | Pushes | Red | Median wait |
| --- | --- | --- | --- |
| from Nov 1 | 90 pushes | 10% red | 5m 00s |
| from Nov 26 | 110 pushes | 25% red | 7m 00s |
| from Dec 20 | 1 push | 100% red | - |

The whole wait got 2m 00s slower around Dec 3: 5m 00s before, 7m 00s since.

### Slower

- `npm test` in `test (1)`: 2m 00s slower, from 3m 20s to 5m 20s, around Dec 3. `.github/workflows/ci.yml:12`. Merged then: https://github.com/acme/shop/commits/main?since=2026-12-02&until=2026-12-03

### Faster

- `lint`: 50s faster, from 1m 30s to 40s, around Nov 20. Merged then: https://github.com/acme/shop/commits/main?since=2026-11-19&until=2026-11-20
