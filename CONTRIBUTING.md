# Contributing

## A finding is wrong

Open an issue with the "A finding is wrong" form. If the repository is public, its name is enough to reproduce the report. If it is private, the part of `gh ciwait --json` about that finding helps; look it over first, since it holds names of jobs and steps.

## Code

You need Go, in the version that `go.mod` names.

```
go test ./...
go run . cli/cli --pushes 30
```

The packages, in the order data goes through them:

- `internal/github` lists runs and jobs, keeps to GitHub's limits, and caches what never changes.
- `internal/workflow` reads the workflow files: what waits for what, and what each step is for.
- `internal/analyze` rebuilds each push, looks for causes, and replays every fix to price it. The causes are in `causes.go` (slow), `red.go` (failed) and `files.go` (needless for what the pull request changes).
- `internal/stats` holds the few statistics it needs.
- `internal/report` writes the result for a terminal, as Markdown or as JSON.
- `internal/cli` reads the arguments.

### A new cause

Each cause is a function that returns findings. A good one points to something a person can change in an afternoon, and names the file and line.

Its test plants the problem in a simulated CI (`sim_test.go`) and has a second world where it is fixed. Add both to `TestPlantedCauseComesFirst`: the finding must come first, and the saving it promises must match what the pushes gain in the fixed world. `TestHealthyRepositoryIsLeftAlone` must still pass: it has nothing to find.

Then run it on a few public repositories and read the reports as if you had to act on them. That finds what tests don't.

### Style

- Reports are read by people in a hurry. Short sentences, no jargon, no advice that doesn't follow from the runs.
- Names of jobs, steps and files come from strangers' pull requests. Everything printed goes through `report.Clean`.
- Think twice before adding a dependency.

`go test ./internal/report -update` rewrites the sample reports in `testdata`. Look at the diff before you commit it.
