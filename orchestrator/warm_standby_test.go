package function

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	computepb "cloud.google.com/go/compute/apiv1/computepb"
)

func TestWarmStandbyWindowParsing(t *testing.T) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}

	t.Setenv("GCRUNNER_WARM_STANDBY_WINDOW", "always")
	sat := time.Date(2026, 12, 12, 23, 0, 0, 0, loc)
	if !warmStandbyWindowActive(sat) {
		t.Fatal("always window must be active on Saturday night")
	}

	t.Setenv("GCRUNNER_WARM_STANDBY_WINDOW", "mon-fri:08:00-19:00:America/New_York")
	monNoon := time.Date(2026, 12, 14, 12, 0, 0, 0, loc)
	monEvening := time.Date(2026, 12, 14, 19, 30, 0, 0, loc)
	if !warmStandbyWindowActive(monNoon) {
		t.Fatal("expected Monday noon ET to be inside window")
	}
	if warmStandbyWindowActive(monEvening) {
		t.Fatal("expected Monday 19:30 ET to be outside window")
	}
	if warmStandbyWindowActive(sat) {
		t.Fatal("expected Saturday to be outside mon-fri window")
	}
}

func TestInProgressPooledJobEnqueuesDeduplicatedStandby(t *testing.T) {
	t.Setenv("GCRUNNER_WARM_STANDBY_TTL", "15m")
	t.Setenv("GCRUNNER_WARM_STANDBY_WINDOW", "always")

	origSchedule, origNow := schedule, warmPoolNow
	t.Cleanup(func() { schedule, warmPoolNow = origSchedule, origNow })
	warmPoolNow = func() time.Time { return time.Unix(1700000123, 0) }

	var gotPath, gotName string
	schedule = func(_ context.Context, path string, _ []byte, name string, _ time.Time) error {
		gotPath = path
		gotName = name
		return nil
	}

	event := WorkflowJobEvent{
		Action:      "in_progress",
		WorkflowJob: WorkflowJob{ID: 42, RunID: 7, Labels: []string{"gcrunner=pool/runner=backend-highcpu"}},
		Repository:  Repository{FullName: "appwrite-labs/cloud", Name: "cloud", Owner: RepositoryOwner{Login: "appwrite-labs"}},
	}
	if code := deliverWebhookEnqueuing(t, event, nil); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if gotPath != standbyPath {
		t.Fatalf("scheduled path = %q, want %q", gotPath, standbyPath)
	}
	if !strings.HasPrefix(gotName, "standby-backend-highcpu-") {
		t.Fatalf("scheduled name = %q, want prefix standby-backend-highcpu-", gotName)
	}
}

func TestStandbyHandledJobSkipsProvisionWhenAlreadyInProgress(t *testing.T) {
	origLookup, origStatus := poolRunnersLookup, queuedJobStatus
	t.Cleanup(func() { poolRunnersLookup, queuedJobStatus = origLookup, origStatus })
	queuedJobStatus = func(_ context.Context, _, _ string, _ int64) (string, error) {
		return jobStatusInProgress, nil
	}
	poolRunnersLookup = func(_ context.Context, _, _, _ string) (int, map[string]bool, error) {
		t.Fatal("poolRunnersLookup must not be needed when job is already in_progress on a standby")
		return 0, nil, nil
	}

	event := WorkflowJobEvent{
		Action:      "queued",
		WorkflowJob: WorkflowJob{ID: 42, RunID: 7, Labels: []string{"gcrunner=pool/runner=backend-highcpu"}},
		Repository:  Repository{FullName: "appwrite-labs/cloud", Name: "cloud", Owner: RepositoryOwner{Login: "appwrite-labs"}},
	}
	handled, err := standbyHandledJob(context.Background(), event, parseJobLabels(event.WorkflowJob.Labels))
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v, want true, nil", handled, err)
	}
}

func TestStandbyHandledJobSkipsProvisionWhenWarmRunnerPicksUp(t *testing.T) {
	origLookup, origStatus, origDelays := poolRunnersLookup, queuedJobStatus, standbyPollDelays
	t.Cleanup(func() {
		poolRunnersLookup, queuedJobStatus, standbyPollDelays = origLookup, origStatus, origDelays
	})
	standbyPollDelays = []time.Duration{time.Millisecond}
	poolRunnersLookup = func(_ context.Context, _, _, _ string) (int, map[string]bool, error) {
		return 1, map[string]bool{}, nil
	}
	calls := 0
	queuedJobStatus = func(_ context.Context, _, _ string, _ int64) (string, error) {
		calls++
		if calls == 1 {
			return jobStatusQueued, nil
		}
		return jobStatusInProgress, nil
	}

	event := WorkflowJobEvent{
		Action:      "queued",
		WorkflowJob: WorkflowJob{ID: 42, RunID: 7, Labels: []string{"gcrunner=pool/runner=backend-highcpu"}},
		Repository:  Repository{FullName: "appwrite-labs/cloud", Name: "cloud", Owner: RepositoryOwner{Login: "appwrite-labs"}},
	}
	handled, err := standbyHandledJob(context.Background(), event, parseJobLabels(event.WorkflowJob.Labels))
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v, want true, nil", handled, err)
	}
}

func TestStandbyHandledJobImmediatelyMissesWhenPoolEmpty(t *testing.T) {
	origLookup, origVMs, origStatus := poolRunnersLookup, standbyVMsLookup, queuedJobStatus
	t.Cleanup(func() { poolRunnersLookup, standbyVMsLookup, queuedJobStatus = origLookup, origVMs, origStatus })
	poolRunnersLookup = func(_ context.Context, _, _, _ string) (int, map[string]bool, error) {
		return 0, map[string]bool{}, nil
	}
	standbyVMsLookup = func(_ context.Context, _ string) ([]string, error) {
		return nil, nil
	}
	calls := 0
	queuedJobStatus = func(_ context.Context, _, _ string, _ int64) (string, error) {
		calls++
		return jobStatusQueued, nil
	}

	event := WorkflowJobEvent{
		Action:      "queued",
		WorkflowJob: WorkflowJob{ID: 42, RunID: 7, Labels: []string{"gcrunner=pool/runner=backend-highcpu"}},
		Repository:  Repository{FullName: "appwrite-labs/cloud", Name: "cloud", Owner: RepositoryOwner{Login: "appwrite-labs"}},
	}
	handled, err := standbyHandledJob(context.Background(), event, parseJobLabels(event.WorkflowJob.Labels))
	if err != nil || handled || calls != 1 {
		t.Fatalf("handled=%v err=%v calls=%d, want false, nil, 1", handled, err, calls)
	}
}

func TestStandbyHandledJobWaitsWhenStandbyVMJustFlippedBusy(t *testing.T) {
	origLookup, origVMs, origStatus, origDelays := poolRunnersLookup, standbyVMsLookup, queuedJobStatus, standbyPollDelays
	t.Cleanup(func() {
		poolRunnersLookup, standbyVMsLookup, queuedJobStatus, standbyPollDelays = origLookup, origVMs, origStatus, origDelays
	})
	standbyPollDelays = []time.Duration{time.Millisecond}
	// Standby already flipped busy=true before GitHub updated job.status.
	poolRunnersLookup = func(_ context.Context, _, _, _ string) (int, map[string]bool, error) {
		return 0, map[string]bool{"gcrunner-standby-frontend-highcpu-1": true}, nil
	}
	standbyVMsLookup = func(_ context.Context, _ string) ([]string, error) {
		return []string{"gcrunner-standby-frontend-highcpu-1"}, nil
	}
	calls := 0
	queuedJobStatus = func(_ context.Context, _, _ string, _ int64) (string, error) {
		calls++
		if calls == 1 {
			return jobStatusQueued, nil
		}
		return jobStatusInProgress, nil
	}

	event := WorkflowJobEvent{
		Action:      "queued",
		WorkflowJob: WorkflowJob{ID: 42, RunID: 7, Labels: []string{"gcrunner=pool/runner=frontend-highcpu"}},
		Repository:  Repository{FullName: "appwrite-labs/cloud", Name: "cloud", Owner: RepositoryOwner{Login: "appwrite-labs"}},
	}
	handled, err := standbyHandledJob(context.Background(), event, parseJobLabels(event.WorkflowJob.Labels))
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v, want true, nil", handled, err)
	}
}

func TestHandleStandbyCreatesSingleStandbyVMWithTTLAndLabels(t *testing.T) {
	t.Setenv("GCRUNNER_WARM_STANDBY_TTL", "15m")
	t.Setenv("GCRUNNER_WARM_STANDBY_WINDOW", "always")
	t.Setenv("GCP_PROJECT", "p")
	t.Setenv("GCE_REGION", "us-east4")
	t.Setenv("GCRUNNER_ZONES", "us-east4-a")

	origRunSource, origPool, origVMs, origJIT, origInsert, origNow, origFetch :=
		runSource, poolRunnersLookup, standbyVMsLookup, mintStandbyJIT, insertInstance, warmPoolNow, fetchRepositoryFile
	t.Cleanup(func() {
		runSource, poolRunnersLookup, standbyVMsLookup, mintStandbyJIT, insertInstance, warmPoolNow, fetchRepositoryFile =
			origRunSource, origPool, origVMs, origJIT, origInsert, origNow, origFetch
	})

	fetchRepositoryFile = func(_ context.Context, _, _, _, _ string) ([]byte, error) {
		return nil, errConfigNotFound
	}

	origForks := forkWorkflowsLookup
	t.Cleanup(func() { forkWorkflowsLookup = origForks })
	forkWorkflowsLookup = func(context.Context, string, string) (bool, error) { return false, nil }

	warmPoolNow = func() time.Time { return time.Unix(1700000500, 0) }
	runSource = func(_ context.Context, e WorkflowJobEvent) (string, error) { return e.Repository.FullName, nil }
	poolRunnersLookup = func(_ context.Context, _, _, _ string) (int, map[string]bool, error) {
		return 0, map[string]bool{"gcrunner-standby-backend-highcpu-1": true}, nil
	}
	standbyVMsLookup = func(_ context.Context, _ string) ([]string, error) {
		// One busy standby VM should not block spawning a fresh idle standby.
		return []string{"gcrunner-standby-backend-highcpu-1"}, nil
	}
	mintStandbyJIT = func(_ context.Context, _, _, name string, _ []string) (string, error) {
		return "jit-" + name, nil
	}

	var created *computepb.Instance
	insertInstance = func(_ context.Context, _ string, inst *computepb.Instance) error {
		created = inst
		return nil
	}

	event := WorkflowJobEvent{
		Action: "in_progress",
		WorkflowJob: WorkflowJob{
			ID:     42,
			RunID:  7,
			Labels: []string{"gcrunner=pool/machine=n2d-highcpu-32/disk=80gb/disk-type=pd-balanced"},
		},
		Repository: Repository{FullName: "appwrite-labs/cloud", Name: "cloud", Private: true, Owner: RepositoryOwner{Login: "appwrite-labs"}},
	}
	if err := handleStandby(context.Background(), event); err != nil {
		t.Fatalf("handleStandby: %v", err)
	}
	if created == nil {
		t.Fatal("expected standby VM to be created")
	}
	pool := standbyPoolKey(event.Repository, event.WorkflowJob.Labels)
	if !strings.HasPrefix(pool, "n2d-highcpu-32-") {
		t.Fatalf("pool = %q, want the preset and a repository hash", pool)
	}
	if !strings.HasPrefix(created.GetName(), "gcrunner-standby-"+pool+"-") {
		t.Fatalf("VM name = %q, want prefix gcrunner-standby-%s-", created.GetName(), pool)
	}
	if created.Labels[standbyLabelKey] != pool {
		t.Fatalf("standby label = %q, want %s", created.Labels[standbyLabelKey], pool)
	}
	if got := created.GetScheduling().GetMaxRunDuration().GetSeconds(); got != int64((15*time.Minute + lifetime("")).Seconds()) {
		t.Fatalf("MaxRunDuration = %ds, want %ds", got, int64((15*time.Minute + lifetime("")).Seconds()))
	}
	var startup string
	for _, item := range created.GetMetadata().GetItems() {
		if item.GetKey() == "startup-script" {
			startup = item.GetValue()
		}
	}
	if !strings.Contains(startup, "sleep 900") {
		t.Fatalf("startup script did not apply 15m (900s) idle watchdog")
	}
}

func TestStandbyPoolsAreScopedToTheirRepository(t *testing.T) {
	labels := []string{"gcrunner=pool/runner=backend-highcpu"}
	other := Repository{FullName: "appwrite-labs/console", Name: "console", Owner: RepositoryOwner{Login: "appwrite-labs"}}
	if standbyPoolKey(cloudRepository, labels) == standbyPoolKey(other, labels) {
		t.Fatalf("two repositories share standby pool %q", standbyPoolKey(cloudRepository, labels))
	}
	renamed := Repository{FullName: "Appwrite-Labs/Cloud"}
	if standbyPoolKey(cloudRepository, labels) != standbyPoolKey(renamed, labels) {
		t.Errorf("pool key depends on the repository name's case")
	}

	origSchedule, origNow := schedule, warmPoolNow
	t.Cleanup(func() { schedule, warmPoolNow = origSchedule, origNow })
	warmPoolNow = func() time.Time { return time.Unix(1700000500, 0) }
	names := map[string]bool{}
	schedule = func(_ context.Context, _ string, _ []byte, name string, _ time.Time) error {
		names[name] = true
		return nil
	}
	for _, repository := range []Repository{cloudRepository, other} {
		if err := enqueueStandby(context.Background(), nil, repository, labels); err != nil {
			t.Fatal(err)
		}
	}
	if len(names) != 2 {
		t.Errorf("standby tasks %v, want one per repository in the same minute", names)
	}

	long := []string{"gcrunner=pool/runner=an-extremely-long-runner-preset-name-for-testing"}
	name := "gcrunner-standby-" + standbyPoolKey(cloudRepository, long) + "-1700000500"
	if !regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`).MatchString(name) {
		t.Errorf("standby VM name %q is not a valid Compute Engine name", name)
	}
}

// A standby can take a fork's pooled job before its queued task runs, so the
// run is still refused and cancelled even though GitHub reports it started.
func TestAForkRunAStandbyAlreadyTookIsCancelled(t *testing.T) {
	withRunSourceLookup(t)
	origStatus := queuedJobStatus
	t.Cleanup(func() { queuedJobStatus = origStatus })
	queuedJobStatus = func(context.Context, string, string, int64) (string, error) { return jobStatusInProgress, nil }
	gh := &github{checkStatus: http.StatusCreated, headRepository: "mallory/cloud"}
	useGitHub(t, gh)
	code := deliverTask(t, "/task/queued", WorkflowJobEvent{
		Action:      "queued",
		WorkflowJob: WorkflowJob{ID: 42, Name: "build", RunID: 7, HeadSHA: "6d8b388", Labels: []string{"gcrunner=pool/runner=backend-highcpu"}},
		Repository:  cloudRepository,
	})
	if code != http.StatusOK {
		t.Errorf("status %d, want 200", code)
	}
	if len(gh.checks) != 1 || gh.cancels != 1 {
		t.Fatalf("%d check runs and %d cancels, want the fork's run failed and cancelled", len(gh.checks), gh.cancels)
	}
}

// GitHub gives a standby only jobs with its whole label, so presets that
// shorten to the same name, or one preset with another disk, are other pools.
func TestStandbyPoolsAreScopedToTheirWholeLabel(t *testing.T) {
	seen := map[string]string{}
	for _, label := range []string{
		"gcrunner=pool/runner=integration-tests-backend-large",
		"gcrunner=pool/runner=integration-tests-backend-small",
		"gcrunner=pool/runner=integration-tests-backend-small/disk=200gb",
	} {
		key := standbyPoolKey(cloudRepository, []string{label})
		if other, ok := seen[key]; ok {
			t.Errorf("%q and %q share standby pool %q", label, other, key)
		}
		seen[key] = label
	}
}

var poolAccessCases = []struct {
	name          string
	private       bool
	forkWorkflows string
	status        int
	allowed       bool
	retried       bool
}{
	{name: "public repository", forkWorkflows: `{"run_workflows_from_fork_pull_requests": false}`},
	{name: "private with fork workflows", private: true, forkWorkflows: `{"run_workflows_from_fork_pull_requests": true}`},
	{name: "private without fork workflows", private: true, forkWorkflows: `{"run_workflows_from_fork_pull_requests": false}`, allowed: true},
	{name: "setting forbidden", private: true, forkWorkflows: `{"message": "Resource not accessible by integration"}`, status: http.StatusForbidden},
	{name: "setting not found", private: true, forkWorkflows: `{}`, status: http.StatusNotFound},
	{name: "rate limited", private: true, forkWorkflows: `{"message": "API rate limit exceeded"}`, status: http.StatusForbidden, retried: true},
	{name: "GitHub down", private: true, forkWorkflows: `{}`, status: http.StatusBadGateway, retried: true},
	{name: "answer without the setting", private: true, forkWorkflows: `{}`, retried: true},
}

// GitHub can start a fork's job on a pooled runner before gcrunner sees it, so
// neither a standby nor a pooled job's own VM exists where forks can run workflows.
func TestPooledRunnersNeedARepositoryWithoutForkWorkflows(t *testing.T) {
	t.Setenv("GCRUNNER_WARM_STANDBY_TTL", "15m")
	t.Setenv("GCRUNNER_WARM_STANDBY_WINDOW", "always")
	origSource, origVM, origPool, origVMs, origJIT, origStandby, origFetch, origStatus :=
		runSource, provisionVM, poolRunnersLookup, standbyVMsLookup, mintStandbyJIT, provisionStandbyVM, fetchRepositoryFile, queuedJobStatus
	t.Cleanup(func() {
		runSource, provisionVM, poolRunnersLookup, standbyVMsLookup, mintStandbyJIT, provisionStandbyVM, fetchRepositoryFile, queuedJobStatus =
			origSource, origVM, origPool, origVMs, origJIT, origStandby, origFetch, origStatus
	})
	runSource = func(_ context.Context, e WorkflowJobEvent) (string, error) { return e.Repository.FullName, nil }
	poolRunnersLookup = func(context.Context, string, string, string) (int, map[string]bool, error) { return 0, nil, nil }
	standbyVMsLookup = func(context.Context, string) ([]string, error) { return nil, nil }
	queuedJobStatus = func(context.Context, string, string, int64) (string, error) { return "queued", nil }
	fetchRepositoryFile = func(context.Context, string, string, string, string) ([]byte, error) { return nil, errConfigNotFound }
	origSchedule := schedule
	t.Cleanup(func() { schedule = origSchedule })
	schedule = func(context.Context, string, []byte, string, time.Time) error { return nil }
	var vms, standbys, minted int
	provisionVM = func(context.Context, WorkflowJobEvent, *RunnerLabels) error { vms++; return nil }
	mintStandbyJIT = func(context.Context, string, string, string, []string) (string, error) { minted++; return "jit", nil }
	provisionStandbyVM = func(context.Context, *RunnerLabels, string, string, string, string, string, time.Duration) error {
		standbys++
		return nil
	}

	for _, tc := range poolAccessCases {
		t.Run(tc.name, func(t *testing.T) {
			vms, standbys, minted = 0, 0, 0
			gh := &github{checkStatus: http.StatusCreated, forkWorkflows: tc.forkWorkflows, forkWorkflowsStatus: tc.status}
			useGitHub(t, gh)
			repository := cloudRepository
			repository.Private = tc.private
			event := WorkflowJobEvent{
				WorkflowJob: WorkflowJob{ID: 42, Name: "build", RunID: 7, HeadSHA: "6d8b388", Labels: []string{"gcrunner=pool/machine=n2d-highcpu-32"}},
				Repository:  repository,
			}
			wantCode, wantVMs, wantRefused := http.StatusOK, 0, 1
			if tc.allowed {
				wantVMs, wantRefused = 1, 0
			}
			if tc.retried {
				wantCode, wantRefused = http.StatusInternalServerError, 0
			}

			event.Action = "in_progress"
			if code := deliverTask(t, standbyPath, event); code != wantCode {
				t.Errorf("standby task: status %d, want %d", code, wantCode)
			}
			if standbys != wantVMs || minted != wantVMs {
				t.Errorf("%d standbys and %d registrations, want %d", standbys, minted, wantVMs)
			}

			event.Action = "queued"
			if code := deliverTask(t, "/task/queued", event); code != wantCode {
				t.Errorf("queued task: status %d, want %d", code, wantCode)
			}
			if vms != wantVMs {
				t.Errorf("%d VMs for the job, want %d", vms, wantVMs)
			}
			if len(gh.checks) != wantRefused || gh.cancels != wantRefused {
				t.Errorf("%d failed checks and %d cancels, want %d", len(gh.checks), gh.cancels, wantRefused)
			}
		})
	}
}
