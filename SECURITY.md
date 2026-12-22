# Security

Please report a vulnerability in private, with "Report a vulnerability" on the repository's Security tab. The newest release is the one that gets fixes.

What matters most here:

- `gh ciwait` only sends GET requests and GraphQL queries, never one that writes, to the GitHub host you name, with the credentials `gh` already has. It never prints or stores them.
- Names of jobs, steps, branches and files can be written by anyone who opens a pull request. They must not be able to run anything, rewrite your terminal, or hide text from you in a report.
- The cache holds what GitHub says about runs and jobs: names, branches, times, and who started them. Only you can read it. `gh ciwait cache --clear` deletes it.
- Releases are built by the workflow in this repository and carry attestations. `gh attestation verify` checks them.
