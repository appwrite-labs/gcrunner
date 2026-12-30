package function

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type pendingTask struct {
	path string
	body []byte
}

// recovery stands in for GitHub, Compute Engine and Cloud Tasks around job 42
// of run 7: GitHub reports the job as github.jobStatus, its VM is in zone (""
// when gone), and task names are unique as in Cloud Tasks.
type recovery struct {
	t             *testing.T
	github        *github
	zone          string
	runners       []RunnerLabels
	pending       []pendingTask
	names         map[string]bool
	failSchedule  int
	failProvision int
	created       time.Time
}

func newRecovery(t *testing.T, config string) *recovery {
	t.Helper()
	r := &recovery{t: t, github: &github{jobStatus: "queued"}, names: map[string]bool{}}
	useGitHub(t, r.github)
	originalProvision, originalZone, originalFetch, originalSchedule, originalStatus := provisionVM, findZone, fetchRepositoryFile, schedule, queuedJobStatus
	t.Cleanup(func() {
		provisionVM, findZone, fetchRepositoryFile, schedule, queuedJobStatus = originalProvision, originalZone, originalFetch, originalSchedule, originalStatus
		configCache.configs = map[string]configCacheEntry{}
	})
	r.useConfig(config)
	queuedJobStatus = jobStatus
	provisionVM = func(_ context.Context, _ WorkflowJobEvent, labels *RunnerLabels) error {
		if r.failProvision > 0 {
			r.failProvision--
			return errors.New("every zone out of quota")
		}
		r.runners = append(r.runners, *labels)
		return nil
	}
	findZone = func(context.Context, string) (string, error) { return r.zone, nil }
	schedule = func(_ context.Context, path string, body []byte, name string, at time.Time) error {
		if r.failSchedule > 0 {
			r.failSchedule--
			return errors.New("cloud tasks unavailable")
		}
		if r.names[name] {
			return fmt.Errorf("create task: %w", status.Error(codes.AlreadyExists, "task exists"))
		}
		if !at.After(time.Now()) {
			t.Errorf("task %s due %s, want later", name, at)
		}
		r.names[name] = true
		r.pending = append(r.pending, pendingTask{path, body})
		return nil
	}
	return r
}

func (r *recovery) useConfig(config string) {
	configCache.configs = map[string]configCacheEntry{}
	fetchRepositoryFile = func(_ context.Context, _, _, _, _ string) ([]byte, error) { return []byte(config), nil }
}

func (r *recovery) deliver(task pendingTask) int {
	request := httptest.NewRequest(http.MethodPost, task.path, strings.NewReader(string(task.body)))
	request.Header.Set("X-CloudTasks-TaskName", "task-42")
	response := httptest.NewRecorder()
	HandleTask(response, request)
	return response.Code
}

// queue delivers the job's queued task, as the webhook does.
func (r *recovery) queue() {
	r.t.Helper()
	body := fmt.Sprintf(`{"action": "queued", "workflow_job": {"id": 42, "name": "deploy", "run_id": 7, "labels": ["gcrunner=7/runner=deploy"], "created_at": %q}, `+
		`"repository": {"full_name": "appwrite-labs/cloud", "name": "cloud", "owner": {"login": "appwrite-labs"}}}`, r.created.Format(time.RFC3339))
	if code := r.deliver(pendingTask{"/task/queued", []byte(body)}); code != http.StatusOK {
		r.t.Fatalf("queued task: status %d, want 200", code)
	}
}

// next delivers the earliest scheduled task and reports its status, or false
// when none is left.
func (r *recovery) next() (int, bool) {
	if len(r.pending) == 0 {
		return 0, false
	}
	task := r.pending[0]
	r.pending = r.pending[1:]
	code := r.deliver(task)
	if code != http.StatusOK {
		r.pending = append([]pendingTask{task}, r.pending...)
	}
	return code, true
}

// drain delivers scheduled tasks, retrying failures as Cloud Tasks does,
// until none is left.
func (r *recovery) drain() {
	r.t.Helper()
	for range 20 {
		if _, ok := r.next(); !ok {
			return
		}
	}
	r.t.Fatal("checks never stopped")
}

const deployConfig = "runners:\n  deploy:\n    machine: n2d-standard-2\n"

func TestAJobStillQueuedAfterItsVMIsGoneGetsAtMostThreeNewRunners(t *testing.T) {
	r := newRecovery(t, deployConfig)
	r.queue()
	r.drain()
	if len(r.runners) != 4 {
		t.Errorf("%d runners, want the first and 3 replacements", len(r.runners))
	}

	// A sweep of the run queues only the job whose webhook never arrived.
	stranded := WorkflowJob{ID: 43, Status: "queued", RunID: 7, Labels: []string{"gcrunner=7/runner=deploy"}, CreatedAt: time.Now().Add(-10 * time.Minute)}
	received, fresh, started, hosted := stranded, stranded, stranded, stranded
	received.ID = 42
	fresh.ID, fresh.CreatedAt = 44, time.Now()
	started.ID, started.Status = 45, "in_progress"
	hosted.ID, hosted.Labels = 46, []string{"ubuntu-latest"}
	r.github.latest = []WorkflowJob{received, stranded, fresh, started, hosted}
	var queued []int64
	original := enqueue
	t.Cleanup(func() { enqueue = original })
	enqueue = func(_ context.Context, _ string, _ []byte, id int64) error {
		if id == received.ID {
			return fmt.Errorf("create task: %w", status.Error(codes.AlreadyExists, "task exists"))
		}
		queued = append(queued, id)
		return nil
	}
	body := `{"workflow_job": {"run_id": 7}, "repository": {"name": "cloud", "owner": {"login": "appwrite-labs"}}}`
	if code := r.deliver(pendingTask{sweepPath, []byte(body)}); code != http.StatusOK || !slices.Equal(queued, []int64{stranded.ID}) {
		t.Errorf("sweep: status %d and jobs %v queued, want 200 and job %d alone", code, queued, stranded.ID)
	}
}

func TestACheckLeavesAJobThatDoesNotNeedANewRunner(t *testing.T) {
	for name, c := range map[string]struct {
		status, zone string
		checking     bool
	}{
		"VM booting or listening":                {"queued", "us-east1-b", true},
		"job started":                            {"in_progress", "", false},
		"job finished":                           {"completed", "", false},
		"job waiting on concurrency or approval": {"waiting", "", false},
	} {
		r := newRecovery(t, deployConfig)
		r.queue()
		r.github.jobStatus, r.zone = c.status, c.zone
		if code, _ := r.next(); code != http.StatusOK {
			t.Fatalf("%s: status %d, want 200", name, code)
		}
		if len(r.runners) != 1 || (len(r.pending) == 1) != c.checking {
			t.Errorf("%s: %d runners and %d checks pending, want 1 runner and checking %t", name, len(r.runners), len(r.pending), c.checking)
		}
	}
}

func TestAFailedCheckNeitherOverlapsTheNextNorRaisesTheCap(t *testing.T) {
	for name, c := range map[string]struct {
		fail    func(*recovery)
		code    int
		runners int
	}{
		"scheduling the next check failed and is retried": {func(r *recovery) { r.failSchedule = 1 }, http.StatusInternalServerError, 4},
		"creating the VM failed and is left to the next":  {func(r *recovery) { r.failProvision = 1 }, http.StatusOK, 3},
	} {
		r := newRecovery(t, deployConfig)
		r.queue()
		c.fail(r)
		if code, _ := r.next(); code != c.code {
			t.Fatalf("%s: status %d, want %d", name, code, c.code)
		}
		r.drain()
		if len(r.runners) != c.runners {
			t.Errorf("%s: %d runners, want %d", name, len(r.runners), c.runners)
		}
	}
}

func TestAReplacementRunnerIgnoresConfigChangesSinceTheJobWasQueued(t *testing.T) {
	r := newRecovery(t, deployConfig)
	r.queue()
	r.useConfig("runners:\n  build:\n    machine: n2d-standard-8\n")
	// The first check only records that the VM is gone; the second replaces it.
	for range 2 {
		if code, _ := r.next(); code != http.StatusOK {
			t.Fatalf("status %d, want 200", code)
		}
	}
	if len(r.runners) != 2 || r.runners[1] != r.runners[0] || r.github.cancels != 0 {
		t.Errorf("runners %+v and %d cancels, want the queued runner twice and no cancel", r.runners, r.github.cancels)
	}
}

func TestAQueuedTaskCreatesNoVMForAJobThatLeftTheQueue(t *testing.T) {
	for name, c := range map[string]struct {
		status  string
		age     time.Duration
		runners int
	}{
		"late, still queued":         {"queued", 10 * time.Minute, 1},
		"late, waiting for approval": {"waiting", 10 * time.Minute, 1},
		"late, already started":      {"in_progress", 10 * time.Minute, 0},
		"late, already finished":     {"completed", 10 * time.Minute, 0},
		"on time, not looked up":     {"completed", 0, 1},
	} {
		r := newRecovery(t, deployConfig)
		r.github.jobStatus, r.created = c.status, time.Now().Add(-c.age)
		r.queue()
		if len(r.runners) != c.runners || len(r.pending) != c.runners {
			t.Errorf("%s: %d runners and %d checks pending, want %d of each", name, len(r.runners), len(r.pending), c.runners)
		}
	}
}

func TestAGoneVMIsReplacedOnlyOnTheSecondCheckThatFindsItGone(t *testing.T) {
	r := newRecovery(t, deployConfig)
	r.queue()
	if code, _ := r.next(); code != http.StatusOK || len(r.runners) != 1 || len(r.pending) != 1 {
		t.Fatalf("first check: status %d, %d runners and %d checks pending, want 200, 1 and 1", code, len(r.runners), len(r.pending))
	}
	if code, _ := r.next(); code != http.StatusOK || len(r.runners) != 2 {
		t.Fatalf("second check: status %d and %d runners, want 200 and 2", code, len(r.runners))
	}
}

func TestAVMThatReappearsResetsTheConfirmation(t *testing.T) {
	r := newRecovery(t, deployConfig)
	r.queue()
	r.next() // gone once
	r.zone = "us-east1-b"
	r.next() // back
	r.zone = ""
	r.next() // gone once again
	if len(r.runners) != 1 {
		t.Errorf("%d runners, want only the first: the VM was not gone on two checks in a row", len(r.runners))
	}
	r.next()
	if len(r.runners) != 2 {
		t.Errorf("%d runners, want a replacement after two checks in a row", len(r.runners))
	}
}

func TestAQueuedJobThatAnotherRunnerCanTakeIsNotReplaced(t *testing.T) {
	for name, set := range map[string]func(*github){
		"GitHub already assigned it a runner": func(g *github) { g.jobRunnerID = 91 },
		"an idle runner with its labels is online": func(g *github) {
			g.idleLabels = []string{"self-hosted", "gcrunner=7/runner=deploy"}
		},
		"an idle runner with its labels in other case is online": func(g *github) {
			g.idleLabels = []string{"Self-Hosted", "GCRUNNER=7/runner=Deploy"}
		},
	} {
		r := newRecovery(t, deployConfig)
		r.queue()
		set(r.github)
		for range 4 {
			if code, _ := r.next(); code != http.StatusOK {
				t.Fatalf("%s: status %d, want 200", name, code)
			}
		}
		if len(r.runners) != 1 || len(r.pending) != 1 {
			t.Errorf("%s: %d runners and %d checks pending, want 1 runner and still checking", name, len(r.runners), len(r.pending))
		}
	}
}

func TestAnIdleRunnerWithOtherLabelsDoesNotBlockAReplacement(t *testing.T) {
	r := newRecovery(t, deployConfig)
	r.github.idleLabels = []string{"self-hosted", "gcrunner=7/runner=build"}
	r.queue()
	r.next()
	r.next()
	if len(r.runners) != 2 {
		t.Errorf("%d runners, want a replacement", len(r.runners))
	}
}
