# gh-ciwait

What keeps your pull requests waiting for CI, and what to fix first.

`gh ciwait` reads a repository's GitHub Actions history, works out which jobs and steps decide how long a push waits, and ranks the changes that would shorten it. It is an extension of the [GitHub CLI](https://cli.github.com). There is nothing to configure, and it only reads.

This is the start of its report on [cli/cli](https://github.com/cli/cli), the GitHub CLI itself, on December 22, 2026:

```
How long a push to cli/cli waits for CI
103 pushes, Dec 8 to Dec 22, about 52 a week.

Half of the pushes wait over 7m 19s for the 3 required checks, and 1 in 10 over
8m 49s.
74 of 103 went green at the first attempt, 8 had to wait for an approval or a
free slot first and 21 never started.

Where the wait goes
  tests                  74%  5m 31s  ██████████████████████
  setup                  20%  1m 28s  ██████
  builds                  4%     18s  █
  waiting for a machine  <1%      4s  █
  clean-up               <1%      3s  █
  not itemised           <1%      3s  █

Which job ends last
  `build (windows-latest)`  93%  runs 7m 12s
  `build (macos-latest)`     7%  runs 8m 45s

Start here
1. `Run unit and integration tests` takes 5m 23s on one machine in
   `build (windows-latest)`
   Saves about 2m 46s on 100% of pushes, 104 minutes of waiting a week.
   The figure is for twice the machines with half the tests each. Each one
   repeats the rest of the job, about 1m 00s.
   Fix: Add `shard: [1, 2]` to its matrix. Give each one half of
   `go list ./...`.
   .github/workflows/go.yml:15

Then
2. `build (windows-latest)` is much slower than the rest of its matrix
   Saves up to 2m 20s on 93% of pushes, 82 minutes of waiting a week at most.
   It ends 7m 14s into a push. The next slowest of the 3 ends at 5m 12s.
   In 74 pushes it was never the only one of the matrix to fail.
   Fix: If it rarely fails alone, run it on `trunk` or in the merge queue
   instead of on every push. If it has to stay, give it a larger runner. It is a
   required check, so take it off that list too.
   .github/workflows/go.yml:15
```

## Install

```
gh extension install victorgxn/gh-ciwait
```

It needs `gh` 2.3 or later, signed in (`gh auth login`). It runs on Linux, macOS and Windows. It should work with GitHub Enterprise Server too, but nobody has tried that yet: please say how it goes.

## Use

In a clone of your repository:

```
gh ciwait                     # what to fix first
gh ciwait trend               # which jobs got slower or faster, and when
gh ciwait compare --pr 1234   # did that pull request make CI faster?
```

Name another repository with `gh ciwait OWNER/REPO`. The first report takes from half a minute to two minutes, because GitHub hands out jobs one run at a time. After that only new runs are read, and it takes a few seconds. `gh ciwait --help` lists every option.

A push waits until the last check that its merge needs has ended. If the default branch requires certain checks, those are the ones that count. If not, all jobs do; `--required NAME` picks others.

It looks at the last 100 pushes to pull requests, or at 100 spread evenly over the last 7 days when a repository gets more than that, so that one bad afternoon doesn't pass for a habit. `--event push` looks at what runs on your main branch instead, and `--event merge_group` at a merge queue. If nothing runs on pull requests, it takes the pushes by itself.

## What it finds

**Why a green push waits**

| The runs show | The report suggests |
| --- | --- |
| A job got slower one day and stayed so | The commits merged that day |
| A set-up step is fast in most runs and slow in the rest | Fixing the cache it misses, and why it does |
| A job runs lint, types and tests one after another | Running them at the same time in the same job, with the YAML for it |
| The parts of a split test suite take different times | Splitting by duration |
| One test step decides the wait | Splitting it, with the flag your test runner takes |
| One install, build or other step decides the wait | What usually makes that kind of step faster |
| One system or version in a matrix is far slower than the rest | Moving it off pull requests, if it rarely fails alone |
| Several jobs end at about the same time | Shortening them together, since one alone brings nothing |
| A job waits for another and uses nothing from it | Taking it out of `needs` |
| Pull requests that only change documentation wait for the tests | Skipping them, in the way that your required checks allow |
| A job that works in one folder runs for pull requests that only touch others | An `if` on that job |
| Pushes do nothing but bring `main` in | Whether your branch rules ask for that, and what to do instead |
| Jobs wait for a free machine | Starting fewer at once, and which ones take the machines |

**Why a push goes red**

| The runs show | The report suggests |
| --- | --- |
| A job fails for nearly every pull request during the same hours | That it was `main` or a service and not their change, and what would have kept it out |
| Jobs die while they start, or with no step to blame | What usually takes their machine away |
| A job fails, then passes on the same commit | The step that flakes |
| Pushes fail only on lint, formatting or types | Checking that before the push |

**What takes machine time for nothing**

| The runs show | The report suggests |
| --- | --- |
| A run keeps going after a newer push, or runs twice for one commit | The `concurrency` or `on:` block that stops it |
| A merge queue cancels many of its builds (with `--event merge_group`) | What starts them over |
| A job hung for hours | A `timeout-minutes` that fits its history |
| Many short jobs are each billed as a full minute | Merging them |

Only the ones that would make a real difference are shown in full. If nothing would, it says so. What was already fixed isn't suggested again: when something that decided the wait changed for good, the report is about the pushes since then, and says since when. Hours in which no machine was to be had are left out in the same way.

## How far to trust the figures

For every push, it rebuilds the chain of jobs that decided the wait, from GitHub's timestamps and the `needs` in your workflow files. To price a change it replays all those pushes with the change made. Two savings on the same path are never added up.

Each saving says where it comes from:

- **Saves 41s**: pushes in your history already ran that fast.
- **Saves about 41s**: worked out from the times seen. The change itself hasn't been tried.
- **Saves up to 41s**: the ceiling, if the step took no time at all.

The tests simulate a CI with one problem planted in it. The problem has to come out first, and the saving promised has to match, within 15%, what the same pushes gain in a copy of that CI where it is fixed. In forty simulated histories with nothing wrong, nothing may come out as worth acting on.

GitHub's lists of runs are sometimes incomplete, and a push whose slowest workflow is missing looks fast. So every list is checked against what GitHub knows of each commit, and what was missing is read one by one.

`gh ciwait compare` is as careful. It looks at how much your times move by themselves, and when a change is no larger than that, it answers that these pushes can't show a difference.

## What it can't see

- Checks that don't run on GitHub Actions. If one is required, the report names it.
- What happens inside a step. It doesn't read logs, so it can say that the tests take 6 minutes and not which test does.
- How your workflow files looked when an old run started. It reads them as they are now on the default branch.
- What your runners really cost. It uses GitHub's list prices; `--price LABEL=USD` sets others.

## Every Monday, in your repository

This workflow writes the report to the summary page of its own run:

```yaml
name: CI wait
on:
  schedule: [{cron: "0 7 * * 1"}]
  workflow_dispatch:
permissions:
  actions: read
  checks: read
  contents: read
  pull-requests: read
jobs:
  report:
    runs-on: ubuntu-latest
    timeout-minutes: 15
    env:
      GH_TOKEN: ${{ github.token }}
    steps:
      - run: gh extension install victorgxn/gh-ciwait
      - run: gh ciwait ${{ github.repository }} --markdown >> "$GITHUB_STEP_SUMMARY"
```

## For scripts and coding agents

`--json` prints everything the report knows, with a `schema` number that goes up when a field changes meaning. [`skills/ciwait`](skills/ciwait/SKILL.md) teaches a coding agent to run it, make the first fix, and check afterwards that it worked.

## What it reads and keeps

It asks GitHub, as you, for workflow files, runs, jobs, the checks a branch requires, the names of the files that a pull request changes and the size of the Actions caches. It sends nothing anywhere else and collects no usage data.

GitHub allows an account 5,000 requests an hour. The first report on a repository takes a few hundred of them, or over a thousand when every push starts a dozen workflows. Later ones take a few dozen. It always leaves a tenth for your other tools.

A fine-grained token needs read access to Actions and Contents. With Pull requests as well, it can tell what each push changed, and use `compare --pr`. GitHub doesn't let these tokens read the checks of a private repository, so there it has to trust that the lists of runs are complete, and can't say which pushes only bring `main` in.

The runs and jobs already read are kept in your user cache folder. `gh ciwait cache` shows where, and `gh ciwait cache --clear` deletes them.

## Contributing

Reports of findings that are wrong are the most useful thing you can send. See [CONTRIBUTING.md](CONTRIBUTING.md).

## Credits

[joggernaut](https://github.com/usejog/joggernaut) had the idea of telling a team which CI fix to make first from its own run history. The workflow files are read with [actionlint](https://github.com/rhysd/actionlint)'s parser.

[MIT license](LICENSE)
