---
title: "Architecture"
weight: 7
---

# Architecture

gcrunner is built entirely on managed GCP services. There are no persistent servers to operate — just a Cloud Run service that wakes up on demand, provisions an ephemeral VM, and goes back to sleep.

## Overview

```mermaid
graph TD
    GH[GitHub Actions]
    CR[Cloud Run]
    CT[Cloud Tasks]
    SM[Secret Manager]
    GCE[Runner VM]
    GCS[GCS Cache]

    GH -- webhook --> CR
    CR -- enqueue --> CT
    CT -- dispatch --> CR
    CR -- secrets --> SM
    CR -- provision --> GCE
    GCE -- cache --> GCS
    GCE -- self-destruct --> GCE
```

## Job Lifecycle

Each workflow job goes through five stages: webhook receipt, task enqueue, VM provisioning, job execution, and teardown.

```mermaid
sequenceDiagram
    actor Dev as Developer
    participant GH as GitHub Actions
    participant CR as Cloud Run
    participant CT as Cloud Tasks
    participant VM as Runner VM

    Dev->>GH: push / PR
    GH->>CR: workflow_job queued
    CR->>CT: enqueue job
    CT->>CR: /task/queued
    CR->>VM: create VM + JIT config
    VM->>VM: delete JIT config
    VM->>GH: register runner
    GH->>VM: dispatch job
    VM->>VM: execute steps
    GH->>CR: workflow_job completed
    CR->>CT: enqueue completion
    CT->>CR: /task/completed
    CR->>VM: force-delete
    VM->>VM: self-destruct
```

## Components

### Cloud Run (orchestrator)

The orchestrator is the only always-on component (though it scales to zero when idle). It handles three responsibilities:

- **`/webhook`** — Receives `workflow_job` events from GitHub, verifies the HMAC signature, and enqueues a Cloud Tasks task.
- **`/task/queued`** — Provisions a new ephemeral VM for the job. Called by Cloud Tasks, authenticated with OIDC.
- **`/task/check`** — Scheduled 5 minutes after a VM is created. While the job is still queued, it checks again every 5 minutes, and if the job's VM is gone (runner dropped by GitHub, or spot VM preempted before the job started) it provisions a replacement, up to 3 times per job. Called by Cloud Tasks, authenticated with OIDC.
- **`/task/sweep`** — Scheduled 5 to 10 minutes after any queued or completed task of a run, at most once per run every 5 minutes. It lists the run's jobs and queues each gcrunner job that has been queued for 1 to 30 minutes without a `queued` webhook, which GitHub does not send again. Called by Cloud Tasks, authenticated with OIDC.
- **`/task/completed`** — Force-deletes the VM as a safety net after job completion. Called by Cloud Tasks, authenticated with OIDC.

Secrets (GitHub App credentials, webhook secret) are read from Secret Manager at runtime — never stored in environment variables or config files.

### Cloud Tasks (queue)

Cloud Tasks sits between the incoming webhook and the VM provisioning logic. This decoupling provides two important properties:

- **Deduplication** — Task names are derived from the job ID (`job-{id}-queued`). If GitHub retries a webhook, the duplicate task is rejected, so only one VM is ever created per job.
- **Reliability** — Tasks are retried automatically (up to 5 attempts with exponential backoff) if the orchestrator is temporarily unavailable.

### Compute Engine VMs (runners)

VMs are ephemeral — one per job, created on demand, destroyed on completion. Each VM:

1. Boots from an immutable runner image (Ubuntu 24.04 or 22.04).
2. Reads the JIT runner config from the instance metadata server, then immediately deletes it.
3. Matches Docker's bridge MTU to the default-route NIC and restarts Docker before any job runs.
4. Optionally starts the local cache server if a GCS bucket is configured.
5. Registers with GitHub and picks up the job.
6. Deletes itself when the runner exits, whether the job finished or the runner never got one within ten minutes of listening.

Every VM also carries a lifetime cap, the job's `timeout` label or six hours plus a boot allowance, after which Compute Engine deletes it on its own. A job GitHub cancelled while the VM was still booting, or a completed webhook that never reached the orchestrator, cannot leave a VM running longer than that.

The boot disk is set to auto-delete, so no data persists after the VM is gone.

Every VM and its boot disk carry the label `gcrunner=true`, plus any set in the Terraform variable `runner_labels`. Compute Engine bills the disk separately from the VM, so labelling both lets a Cloud Billing report filtered on one label show the whole cost of the runners. Labels apply to VMs created after the change.

```sh
terraform apply -var="project_id=YOUR_PROJECT_ID" -var='runner_labels={"cost-center":"ci"}'
```

#### Docker network MTU

GCE networks commonly use a 1460-byte MTU, while Docker defaults to 1500. At boot, gcrunner reads the default-route NIC's MTU and merges it into `/etc/docker/daemon.json`, preserving unrelated settings and keeping the replacement file root-only (`0600`). It validates the configuration, restarts Docker, and checks the default bridge before starting the runner. Kind copies this bridge MTU when creating its network, so workflows do not need to pre-create a special `kind` network.

On Docker Engine 27+, gcrunner also sets the default MTU for newly created user-defined bridge networks, including Compose networks. Older engines receive only the default-bridge setting. Existing user-defined networks and Docker daemons nested inside containers are not modified; images should not ship a pre-created `kind` network.

This takes effect on new VMs after deploying the orchestrator; no image rebuild is needed. Custom images with Docker require `jq`, `ip`, and a systemd-managed `docker.service`. Images without `dockerd` skip this setup. Invalid configuration or a bridge MTU mismatch stops startup rather than accepting a job with broken networking.

### Secret Manager

Four secrets are stored and never appear in Terraform state or logs:

| Secret | Purpose |
|---|---|
| `gcrunner-app-id` | GitHub App ID |
| `gcrunner-private-key` | GitHub App RSA private key (used to sign JWTs) |
| `gcrunner-webhook-secret` | HMAC key for webhook signature verification |
| `gcrunner-setup-token` | One-time token protecting the setup endpoint |

### GCS Cache Bucket

Each VM runs a local cache server that proxies GitHub Actions cache API calls to GCS. This gives jobs a fast, persistent build cache without any external dependencies. The cache server is scoped per repository (owner + repo), so cache entries don't bleed between repos.

### Container Registry

Each VM is authenticated to an Artifact Registry repository before the job starts and exposes it as `GCRUNNER_REGISTRY`, with a region-local read-through cache as `GCRUNNER_REGISTRY_PULL`. See [Container Registry](../registry/).

## Infrastructure

All GCP resources are managed by Terraform.

```mermaid
graph LR
    subgraph Orchestrator
        SVCFN[gcrunner-function]
    end

    subgraph Runner VM
        SVCRUN[gcrunner-runner]
    end

    subgraph Queue
        SVCTASK[gcrunner-tasks]
    end

    SVCFN -- "create VMs, read secrets, enqueue" --> GCP[(GCP APIs)]
    SVCRUN -- "delete self, cache and registry access" --> GCP
    SVCTASK -- "invoke Cloud Run" --> GCP
```

Three service accounts are used, each scoped to exactly what it needs:

| Service Account | Used by | Key permissions |
|---|---|---|
| `gcrunner-function` | Cloud Run orchestrator | Create/delete VMs, read secrets, enqueue tasks |
| `gcrunner-runner` | Runner VMs | Delete itself, read/write cache bucket, push to registry, pull from regional caches |
| `gcrunner-tasks` | Cloud Tasks | Invoke Cloud Run `/task/*` endpoints |

## Machine Type Resolution

When a job uses `family` or `cpu`/`ram` labels instead of an exact machine type, the orchestrator queries the Compute Engine API to find the smallest available machine that satisfies the constraints. The result is cached per zone for one hour to avoid redundant API calls.

```mermaid
flowchart TD
    A[Parse labels] --> B{machine mode?}
    B -- exact --> C[Use machine= as-is]
    B -- family --> D[Query zone machine types]
    B -- auto --> E[Query n2d machine types]
    D --> F[Filter by cpu and ram]
    E --> F
    F --> G[Pick smallest match]
    G --> H[Create VM]
    C --> H
```

## Spot Capacity

Spot VMs are used by default. If a zone has no Spot capacity or is out of quota, the orchestrator moves to the next zone. If no zone takes the job, Cloud Tasks retries it, up to the 40 attempts the queue allows. A job never switches to an on-demand VM on its own; set `spot=false` to request one.

```mermaid
flowchart LR
    A[Try Spot in zone-a] -- available --> Z[VM created]
    A -- full --> B[Try Spot in zone-b]
    B -- available --> Z
    B -- full --> C[Try the remaining zones]
    C -- available --> Z
    C -- full --> D[Cloud Tasks retries, up to 40 attempts]
```
