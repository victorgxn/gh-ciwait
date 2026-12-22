## How long a push to acme/shop waits for CI

100 pushes, Dec 15 to Dec 22, about 1,200 a week.

Half of the pushes wait over **12m 34s** for the 2 required checks, and 1 in 10 over **21m 30s**.

81 of 100 went green at the first attempt, 14 went red, 4 got cancelled and 1 never started. Of the red ones, 5 failed on something that was broken for everyone, 1 failed because a machine did and 2 passed when they ran again. As far as the runs tell, 6 failed on something of their own.

### Where the wait goes

| Part | Share | A push |
| --- | --- | --- |
| tests | 61% | 7m 43s |
| setup | 30% | 3m 46s |
| clean-up | <1% | 3s |

### Which job ends last

| Job | Of the pushes | Time |
| --- | --- | --- |
| `e2e (chromium, 1/4)` | 72% | runs 10m 10s |
| `a job whose name goes on for much longer than any table could show in full` | 28% | runs 1m 35s |

### Nothing big to fix

No change found here would take much off the wait, alone or with others.

### Machine time

The jobs that these pushes start take about 41,000 minutes a month, free because the repository is public.

### Good to know

- 4 pushes were left out because something was still running.
