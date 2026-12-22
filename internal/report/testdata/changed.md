## How long a push to acme/shop waits for CI

100 pushes spread over Dec 15 to Dec 22, out of about 1,200 a week.

Half of the pushes wait over **12m 34s** for the 2 required checks, and 1 in 10 over **21m 30s**.

That is since Dec 18, when `unit` and what `ci` waits for changed: before, half of them waited over 18m 42s. The rest of this report is about the 52 green pushes since then too.

That leaves out 9 pushes made on Dec 17 between 14:05 and 17:15 UTC, when machines ran short: half of them waited over 25m 00s. It looks like an incident (githubstatus.com lists GitHub's) or a burst, such as a bot opening many pull requests at once, and not like something to fix in the workflows.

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

### Start here

1. **`e2e` and `ci` end at about the same time**  
   Saves about 3m 10s on 90% of pushes, 56 hours of waiting a week. Costs about $31 more a month in machines.  
   The push waits for the last of them, so making one shorter only leaves the others.  
   **Fix:** Shorten them together.
   - `npx playwright test` takes 8m 02s in each of 4 parts. Split the suite into 8 parts instead of 4. (`.github/workflows/e2e.yml:40`)
   - `ci` runs 3 checks one after another. Put them under `parallel`, so that they start together on the same machine. (`.github/workflows/ci.yml:21`)

### Then

2. **`Install` is slow in 30% of its runs**  
   Saves 1m 28s on 30% of pushes, 2.5 hours of waiting a week.  
   It takes 12s in most runs and 1m 40s in 30 of 100.  
   **Fix:** Look at the cache behind it.

   `.github/workflows/ci.yml:14`, for example https://github.com/acme/shop/actions/runs/2

### Smaller

- `build` takes 40s in `ci`: up to 38s on 90% of pushes (`.github/workflows/ci.yml:30`)
- `CI` keeps testing commits that a newer push replaced: frees 1,300 minutes of machine time a month, $8 (`.github/workflows/ci.yml:1`)

### Machine time

The jobs that these pushes start take about 41,000 minutes a month: $412 at GitHub's list prices of December 2026, before what your plan includes.

| Runner | Minutes | A month |
| --- | --- | --- |
| `ubuntu-latest` | 80% | $198 |
| `windows-latest` | 20% | $214 |

### Good to know

- 4 pushes were left out because something was still running.
