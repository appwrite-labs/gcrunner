---
title: "Warm Standby"
weight: 5
---

# Warm Standby

A new VM takes a minute or more to boot before its job starts. For jobs that run often, gcrunner can keep a booted VM waiting, so the next job starts on it at once.

## Pooled jobs

Warm standby applies only to jobs whose `gcrunner` label is `pool` instead of the run id:

```yaml
jobs:
  test:
    runs-on: gcrunner=pool/runner=build
```

A pooled runner is not tied to one run: any job in the repository with the same labels can take it. A pooled job with no standby available gets its own VM as usual.

## Forks

GitHub, not gcrunner, hands jobs to a registered runner, so a fork's job asking for a pooled runner's labels could start on it, with the runner's service account, before gcrunner sees the job. gcrunner therefore starts pooled runners, standby or not, only in private repositories with **Run workflows from fork pull requests** turned off (Settings → Actions → General).

Anywhere else, including where the GitHub App may not read that setting, a pooled job gets a failed check and its run is cancelled. Use `gcrunner=${{ github.run_id }}` there.

The setting is checked when a runner is created. Before turning it on, or making the repository public, set `warm_standby_ttl` to empty and wait out the old TTL, since a standby already waiting stays available to any job until then.

## How it works

When a pooled job starts, gcrunner checks how many runners with that job's labels are idle or still booting. If fewer than `warm_standby_max`, it starts a standby VM registered with the same labels. Starts are limited to one check per repository and `gcrunner` label per minute, so a burst of jobs does not start a burst of standbys.

When the next pooled job is queued and a standby is idle or booting, gcrunner waits a few seconds for GitHub to hand the job to it, and creates a VM only if the job is still queued. A standby that gets no job within `warm_standby_ttl` deletes itself, and like every runner VM it runs one job and is then deleted.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `warm_standby_ttl` | *(empty, disabled)* | How long a standby waits for a job, such as `15m` |
| `warm_standby_window` | `always` | When standbys are started, such as `mon-fri:08:00-19:00:America/New_York`; days are `mon-fri` or `all` |
| `warm_standby_max` | `1` | Most idle standbys kept per repository and `gcrunner` label |

```sh
terraform apply -var="project_id=YOUR_PROJECT_ID" \
  -var="warm_standby_ttl=15m" \
  -var="warm_standby_window=mon-fri:08:00-19:00:America/New_York"
```

A standby costs its machine for up to `warm_standby_ttl` each time it goes unused, so the window is worth limiting to the hours jobs run.
