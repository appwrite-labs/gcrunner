package function

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	computepb "cloud.google.com/go/compute/apiv1/computepb"
)

// What GCE answers for an image that no longer exists. It names the rejected
// field rather than reporting RESOURCE_NOT_FOUND, which is why it used to read
// as retryable.
const deletedImageError = `googleapi: Error 400: Invalid value for field ` +
	`'resource.disks[0].initializeParams.sourceImage': ` +
	`'projects/p/global/images/gcrunner-ubuntu2404-x64-baf37b4-20260917131151'. ` +
	`The referenced image resource cannot be found., invalid`

const missingMachineTypeError = `googleapi: Error 400: Invalid value for field 'resource.machineType': ` +
	`'zones/europe-west3-a/machineTypes/c3-standard-4'. ` +
	`Machine type with name 'c3-standard-4' does not exist in zone 'europe-west3-a'., invalid`

// provision creates a VM across a three-zone pool, with fail naming the zones
// that reject it, and reports the zones tried and the final error.
func provision(t *testing.T, fail map[string]error) ([]string, error) {
	t.Helper()
	t.Setenv("GCRUNNER_ZONES", "europe-west3-a,europe-west1-b,us-central1-a")
	t.Setenv("GCE_REGION", "europe-west1")
	zoneOffset.Store(0)

	var tried []string
	withInsert(t, func(_ context.Context, zone string, _ *computepb.Instance) error {
		tried = append(tried, zone)
		return fail[zone]
	})
	labels := &RunnerLabels{Machine: "c3-standard-4", MachineMode: "exact"}
	return tried, createRunnerInstance(context.Background(), labels, "vm", 1, "jit", "owner", "repo")
}

// A deleted image gets the same answer in every zone and on every retry, so
// walking the pool and handing the task back to Cloud Tasks only queues work
// that cannot succeed ahead of work that can.
func TestADeletedImageIsTriedOnceAndNotRetried(t *testing.T) {
	deleted := errors.New(deletedImageError)
	tried, err := provision(t, map[string]error{"europe-west3-a": deleted, "europe-west1-b": deleted, "us-central1-a": deleted})
	if len(tried) != 1 {
		t.Errorf("tried %v, want one zone", tried)
	}
	if !errors.Is(err, errPermanent) {
		t.Errorf("not marked permanent, so Cloud Tasks would retry it: %v", err)
	}
}

// Machine types are zonal, so the same 400 for one missing from a zone must
// move the walk on rather than give up on the job.
func TestAMachineTypeMissingInOneZoneMovesToTheNext(t *testing.T) {
	tried, err := provision(t, map[string]error{"europe-west3-a": errors.New(missingMachineTypeError)})
	if err != nil {
		t.Fatalf("expected the second zone to succeed: %v", err)
	}
	if len(tried) != 2 {
		t.Errorf("tried %v, want two zones", tried)
	}
}

// queuedTask posts a job queued age ago to /task/queued as Cloud Tasks does,
// with VM provisioning failing as given, and reports the status code and the
// tasks it scheduled.
func queuedTask(t *testing.T, provision error, age time.Duration) (int, []scheduledTask) {
	t.Helper()
	scheduled := recordSchedule(t)
	originalProvision, originalFetch := provisionVM, fetchRepositoryFile
	t.Cleanup(func() {
		provisionVM, fetchRepositoryFile = originalProvision, originalFetch
		configCache.configs = map[string]configCacheEntry{}
	})
	configCache.configs = map[string]configCacheEntry{}
	fetchRepositoryFile = func(_ context.Context, _, _, _, _ string) ([]byte, error) { return nil, errConfigNotFound }
	provisionVM = func(_ context.Context, _ WorkflowJobEvent, _ *RunnerLabels) error { return provision }

	body, err := json.Marshal(WorkflowJobEvent{
		Action:      "queued",
		WorkflowJob: WorkflowJob{ID: 42, RunID: 7, Labels: []string{"gcrunner=7/machine=n2-standard-2"}, CreatedAt: time.Now().Add(-age)},
		Repository:  Repository{FullName: "acme/app", Name: "app", Owner: RepositoryOwner{Login: "acme"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/task/queued", strings.NewReader(string(body)))
	request.Header.Set("X-CloudTasks-TaskName", "task-42")
	response := httptest.NewRecorder()
	HandleTask(response, request)
	return response.Code, *scheduled
}

// Cloud Tasks retries anything but a 2xx, so a permanent failure is
// acknowledged to drop the task, while any other failure is still handed back.
// A secondary rate limit is acknowledged too, with the task scheduled again
// for when GitHub takes requests, until the job has waited too long.
func TestQueuedTaskRetriesOnlyWhatCanSucceed(t *testing.T) {
	permanent := errors.Join(errPermanent, errors.New(deletedImageError))
	if code, _ := queuedTask(t, permanent, 0); code != http.StatusOK {
		t.Errorf("deleted image: status %d, want 200 so Cloud Tasks does not retry", code)
	}
	if code, _ := queuedTask(t, errors.New("every zone out of quota"), 0); code != http.StatusInternalServerError {
		t.Errorf("quota: status %d, want 500 so Cloud Tasks retries", code)
	}
	stub := verifyTask
	verifyTask = verifyTaskToken
	code, _ := queuedTask(t, nil, 0)
	verifyTask = stub
	if code != http.StatusForbidden {
		t.Errorf("no Cloud Tasks token: status %d, want 403", code)
	}
	limited := fmt.Errorf("generate JIT config: %w", &rateLimitError{Wait: 3 * time.Minute})
	var scheduled []scheduledTask
	code, scheduled = queuedTask(t, limited, 0)
	if code != http.StatusOK || len(scheduled) != 1 || scheduled[0].path != "/task/queued" || scheduled[0].event.WorkflowJob.ID != 42 ||
		time.Until(scheduled[0].at).Round(time.Minute) != 3*time.Minute {
		t.Errorf("rate limit: status %d, scheduled %+v, want 200 and job 42 queued again in 3m", code, scheduled)
	}
	registrationPause.Store(time.Now().Add(2 * time.Minute).UnixNano())
	t.Cleanup(func() { registrationPause.Store(0) })
	code, scheduled = queuedTask(t, errors.New("GitHub must not be asked during the pause"), 0)
	if code != http.StatusOK || len(scheduled) != 1 || time.Until(scheduled[0].at).Round(time.Minute) != 2*time.Minute {
		t.Errorf("during the pause: status %d, scheduled %+v, want 200 and the job queued again in 2m", code, scheduled)
	}
	registrationPause.Store(0)
	if code, scheduled := queuedTask(t, limited, deferLimit); code != http.StatusInternalServerError || len(scheduled) != 0 {
		t.Errorf("rate limit past the limit: status %d, scheduled %v, want 500 and nothing scheduled", code, scheduled)
	}
}

// GitHub prolongs a secondary rate limit for a client that keeps asking, so
// after one refusal no registration is sent until the wait it named is over.
func TestARateLimitedRegistrationIsNotRepeatedBeforeItsWait(t *testing.T) {
	gh := &github{registrationWait: "180", tokenExpiry: time.Now().Add(time.Hour)}
	useGitHub(t, gh)
	t.Cleanup(func() { registrationPause.Store(0) })
	for attempt := 1; attempt <= 2; attempt++ {
		_, err := generateJITConfig(context.Background(), "appwrite-labs", "cloud", "gcrunner-7-42", nil)
		var limited *rateLimitError
		if !errors.As(err, &limited) || limited.Wait.Round(time.Minute) != 3*time.Minute || gh.registrations != 1 {
			t.Errorf("attempt %d: %v after %d requests, want a 3m rate limit after one", attempt, err, gh.registrations)
		}
	}
}

func TestShorterResponseHonorsExistingRegistrationPause(t *testing.T) {
	registrationPause.Store(0)
	t.Cleanup(func() { registrationPause.Store(0) })
	long := time.Now().Add(4 * time.Minute)
	extendRegistrationPause(long)
	wait := extendRegistrationPause(time.Now().Add(time.Minute))
	if registrationPause.Load() != long.UnixNano() || wait.Round(time.Minute) != 4*time.Minute {
		t.Fatalf("pause=%d wait=%s, want original deadline and remaining wait", registrationPause.Load(), wait)
	}
}
