package function

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/sync/singleflight"
)

var githubClient = &http.Client{Timeout: 30 * time.Second}

// generateJITConfig creates a just-in-time runner configuration via the GitHub API.
// This replaces the need for config.sh on the VM — the returned blob contains all
// credentials and config needed to start the runner directly with ./run.sh --jitconfig.
func generateJITConfig(ctx context.Context, owner, repo, runnerName string, labels []string) (string, error) {
	installationToken, err := getInstallationToken(ctx, owner)
	if err != nil {
		return "", fmt.Errorf("get installation token: %w", err)
	}

	body := struct {
		Name          string   `json:"name"`
		RunnerGroupID int      `json:"runner_group_id"`
		Labels        []string `json:"labels"`
		WorkFolder    string   `json:"work_folder"`
	}{
		Name:          runnerName,
		RunnerGroupID: 1,
		Labels:        labels,
		WorkFolder:    "_work",
	}
	bodyJSON, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("marshal request body: %w", err)
	}

	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/runners/generate-jitconfig", owner, repo)
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, strings.NewReader(string(bodyJSON)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+installationToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")

	if wait := registrationWait(); wait > 0 {
		return "", &rateLimitError{Wait: wait}
	}
	resp, err := githubClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		respBody, _ := io.ReadAll(resp.Body)
		refused := &githubError{Status: resp.StatusCode, Body: string(respBody)}
		if wait, limited := secondaryLimit(resp, refused.Body); limited {
			log.Printf("GitHub refused runner registration %s: status=%d Retry-After=%q wait=%s", runnerName, resp.StatusCode, resp.Header.Get("Retry-After"), wait)
			wait = extendRegistrationPause(time.Now().Add(wait))
			return "", errors.Join(&rateLimitError{Wait: wait}, refused)
		}
		return "", refused
	}

	var result struct {
		EncodedJITConfig string `json:"encoded_jit_config"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	return result.EncodedJITConfig, nil
}

// getRegistrationToken gets a runner registration token for the given repo.
func getRegistrationToken(ctx context.Context, owner, repo string) (string, error) {
	installationToken, err := getInstallationToken(ctx, owner)
	if err != nil {
		return "", fmt.Errorf("get installation token: %w", err)
	}

	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/runners/registration-token", owner, repo)
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+installationToken)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := githubClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("GitHub returned %d: %s", resp.StatusCode, string(body))
	}

	var result struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	return result.Token, nil
}

// installationTokens keeps each owner's installation token until shortly before it expires.
var installationTokens = &tokenCache{tokens: make(map[string]cachedToken), nowFunc: time.Now}

// tokenRefreshMargin keeps a token from expiring during the request using it.
const tokenRefreshMargin = 5 * time.Minute

type tokenCache struct {
	mu      sync.Mutex
	tokens  map[string]cachedToken
	nowFunc func() time.Time
	group   singleflight.Group
}

type cachedToken struct {
	value     string
	expiresAt time.Time
}

// getInstallationToken returns an installation access token for the owner.
// Failed requests are not remembered.
func getInstallationToken(ctx context.Context, owner string) (string, error) {
	c := installationTokens
	c.mu.Lock()
	token, ok := c.tokens[owner]
	c.mu.Unlock()
	if ok && c.nowFunc().Add(tokenRefreshMargin).Before(token.expiresAt) {
		return token.value, nil
	}

	// Shared by every request waiting on it, so it must outlive the first.
	fetchCtx := context.WithoutCancel(ctx)
	result := c.group.DoChan(owner, func() (any, error) {
		token, err := createInstallationToken(fetchCtx, owner)
		if err != nil {
			return "", err
		}
		c.mu.Lock()
		c.tokens[owner] = token
		c.mu.Unlock()
		return token.value, nil
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-result:
		if r.Err != nil {
			return "", r.Err
		}
		return r.Val.(string), nil
	}
}

func createInstallationToken(ctx context.Context, owner string) (cachedToken, error) {
	appJWT, err := generateAppJWT(ctx)
	if err != nil {
		return cachedToken{}, fmt.Errorf("generate JWT: %w", err)
	}

	installationID, err := getInstallationID(ctx, appJWT, owner)
	if err != nil {
		return cachedToken{}, fmt.Errorf("get installation ID: %w", err)
	}

	endpoint := fmt.Sprintf("https://api.github.com/app/installations/%d/access_tokens", installationID)
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, nil)
	if err != nil {
		return cachedToken{}, err
	}
	req.Header.Set("Authorization", "Bearer "+appJWT)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := githubClient.Do(req)
	if err != nil {
		return cachedToken{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		return cachedToken{}, fmt.Errorf("GitHub returned %d: %s", resp.StatusCode, string(body))
	}

	var result struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return cachedToken{}, err
	}
	return cachedToken{value: result.Token, expiresAt: result.ExpiresAt}, nil
}

// getInstallationID finds the installation ID for a given owner (org or user).
func getInstallationID(ctx context.Context, appJWT, owner string) (int64, error) {
	endpoint := fmt.Sprintf("https://api.github.com/users/%s/installation", owner)
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+appJWT)
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := githubClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return 0, fmt.Errorf("GitHub returned %d: %s", resp.StatusCode, string(body))
	}

	var result struct {
		ID int64 `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0, err
	}
	return result.ID, nil
}

// generateAppJWT creates a JWT signed with the GitHub App's private key.
func generateAppJWT(ctx context.Context) (string, error) {
	appIDStr, err := loadSecret(ctx, "gcrunner-app-id")
	if err != nil {
		return "", fmt.Errorf("get app ID: %w", err)
	}

	keyPEM, err := loadSecret(ctx, "gcrunner-private-key")
	if err != nil {
		return "", fmt.Errorf("get private key: %w", err)
	}

	appID, err := strconv.ParseInt(strings.TrimSpace(appIDStr), 10, 64)
	if err != nil {
		return "", fmt.Errorf("parse app ID: %w", err)
	}

	block, _ := pem.Decode([]byte(keyPEM))
	if block == nil {
		return "", fmt.Errorf("failed to decode PEM block")
	}

	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return "", fmt.Errorf("parse private key: %w", err)
	}

	return signJWT(appID, key)
}

func signJWT(appID int64, key *rsa.PrivateKey) (string, error) {
	now := time.Now()
	claims := jwt.RegisteredClaims{
		IssuedAt:  jwt.NewNumericDate(now.Add(-60 * time.Second)),
		ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
		Issuer:    strconv.FormatInt(appID, 10),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	return token.SignedString(key)
}

// fetchRepositoryContents returns a file from the repository at ref, or from
// the default branch when ref is "", or nil when the repository has no such
// file.
func fetchRepositoryContents(ctx context.Context, owner, repo, path, ref string) ([]byte, error) {
	installationToken, err := getInstallationToken(ctx, owner)
	if err != nil {
		return nil, fmt.Errorf("get installation token: %w", err)
	}
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/contents/%s", owner, repo, path)
	if ref != "" {
		endpoint += "?" + url.Values{"ref": {ref}}.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+installationToken)
	req.Header.Set("Accept", "application/vnd.github.raw+json")
	resp, err := githubClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return io.ReadAll(resp.Body)
	case http.StatusNotFound:
		return nil, nil
	}
	respBody, _ := io.ReadAll(resp.Body)
	return nil, &githubError{Status: resp.StatusCode, Body: string(respBody)}
}

// githubError is a non-2xx answer from the GitHub API.
type githubError struct {
	Status int
	Body   string
}

func (e *githubError) Error() string {
	return fmt.Sprintf("GitHub returned %d: %s", e.Status, e.Body)
}

// rateLimitError is GitHub's secondary rate limit: it wants no request for Wait.
type rateLimitError struct {
	Wait time.Duration
}

func (e *rateLimitError) Error() string {
	return fmt.Sprintf("GitHub secondary rate limit, retry in %s", e.Wait.Round(time.Second))
}

// rateLimitWait is what GitHub asks for when its answer names no time.
const rateLimitWait = time.Minute

// registrationPause is when this instance may next register a runner, in Unix nanoseconds.
var registrationPause atomic.Int64

// registrationWait is how much of the pause is left.
func registrationWait() time.Duration {
	return time.Until(time.Unix(0, registrationPause.Load()))
}

// Concurrent responses may extend a pause but must never shorten it.
func extendRegistrationPause(until time.Time) time.Duration {
	for {
		current := registrationPause.Load()
		if current >= until.UnixNano() {
			return time.Until(time.Unix(0, current))
		}
		if registrationPause.CompareAndSwap(current, until.UnixNano()) {
			return time.Until(until)
		}
	}
}

// secondaryLimit reports whether resp is a secondary rate limit, and how long to stay away.
func secondaryLimit(resp *http.Response, body string) (time.Duration, bool) {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return 0, false
	}
	if !strings.Contains(body, "secondary rate limit") {
		return 0, false
	}
	if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second, true
	}
	return rateLimitWait, true
}

// isForbidden reports whether GitHub refused the request for lack of a
// permission on the App installation.
func isForbidden(err error) bool {
	var ghErr *githubError
	return errors.As(err, &ghErr) && ghErr.Status == http.StatusForbidden
}

type runnerRecord struct {
	ID   int64 `json:"id"`
	Busy bool  `json:"busy"`
}

// findRunner returns the registered runner with this name, or nil.
func findRunner(ctx context.Context, owner, repo, name string) (*runnerRecord, error) {
	installationToken, err := getInstallationToken(ctx, owner)
	if err != nil {
		return nil, fmt.Errorf("get installation token: %w", err)
	}
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/runners?name=%s", owner, repo, name)
	req, err := http.NewRequestWithContext(ctx, "GET", endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+installationToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := githubClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("GitHub returned %d: %s", resp.StatusCode, string(respBody))
	}
	var result struct {
		Runners []runnerRecord `json:"runners"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	if len(result.Runners) == 0 {
		return nil, nil
	}
	return &result.Runners[0], nil
}

// runnerBusy reports whether the runner with this name is registered and running a job.
func runnerBusy(ctx context.Context, owner, repo, name string) (bool, error) {
	runner, err := findRunner(ctx, owner, repo, name)
	if err != nil {
		return false, err
	}
	return runner != nil && runner.Busy, nil
}

// removeIdleRunner deletes a registered runner with this name unless it is busy.
// A JIT registration outlives a failed VM creation, and GitHub refuses a second
// registration under the same name, so retries must clear it first.
func removeIdleRunner(ctx context.Context, owner, repo, name string) error {
	runner, err := findRunner(ctx, owner, repo, name)
	if err != nil || runner == nil {
		return err
	}
	if runner.Busy {
		return fmt.Errorf("runner %s is busy", name)
	}
	// An accepted insert can still be building the VM on a previous task.
	// Check operations first, then the instance in case the insert just finished.
	if err := checkRunnerInsert(ctx, name); err != nil {
		return err
	}
	zone, err := findInstanceZone(ctx, name)
	if err != nil {
		return err
	}
	if zone != "" {
		return fmt.Errorf("VM %s now exists in %s, keeping its registration", name, zone)
	}
	installationToken, err := getInstallationToken(ctx, owner)
	if err != nil {
		return fmt.Errorf("get installation token: %w", err)
	}
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/runners/%d", owner, repo, runner.ID)
	req, err := http.NewRequestWithContext(ctx, "DELETE", endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+installationToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := githubClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("GitHub returned %d: %s", resp.StatusCode, string(respBody))
	}
	log.Printf("Removed stale runner registration %s", name)
	return nil
}

var errRunBusy = errors.New("run still in progress")

// rerunWorkflowJob re-queues a job and its dependents as a new attempt of its
// run. GitHub refuses a rerun while the run is busy, when an earlier call
// already started it, and when the App lacks actions: write. Only a rerun
// that took is done, shown by this job's execution no longer being listed;
// anything else is an error so the task comes back later.
func rerunWorkflowJob(ctx context.Context, owner, repo string, job WorkflowJob) error {
	installationToken, err := getInstallationToken(ctx, owner)
	if err != nil {
		return fmt.Errorf("get installation token: %w", err)
	}
	current, jobs, err := listedJob(ctx, owner, repo, job, installationToken)
	if err != nil {
		return err
	}
	if current == nil {
		log.Printf("Job %d: rerun already started", job.ID)
		return nil
	}
	// Other reruns may have carried this execution past the attempt the
	// preemption was checked against.
	if current.RunAttempt >= rerunAttempts {
		log.Printf("Job %d: carried into attempt %d, not rerunning past attempt %d", job.ID, current.RunAttempt, rerunAttempts)
		return nil
	}
	run, err := fetchRun(ctx, owner, repo, job.RunID, installationToken)
	if err != nil {
		return err
	}
	// A sibling may have started a new attempt while we paged through the jobs.
	if run.Status != runStatusCompleted || run.RunAttempt > current.RunAttempt {
		return errRunBusy
	}
	// A newer push or a person cancelled the run; rerunning it would undo that.
	if run.Conclusion == runConclusionCancelled {
		log.Printf("Job %d: run %d was cancelled, not rerunning", job.ID, job.RunID)
		return nil
	}
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/jobs/%d/rerun", owner, repo, current.ID)
	if run.Conclusion == conclusionFailure && batchPreemptions(ctx, current, jobs) {
		endpoint = fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/runs/%d/rerun-failed-jobs", owner, repo, job.RunID)
	}
	resp, err := githubRequest(ctx, "POST", endpoint, installationToken)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusCreated {
		return nil
	}
	respBody, _ := io.ReadAll(resp.Body)
	refused := &githubError{Status: resp.StatusCode, Body: string(respBody)}
	current, _, err = listedJob(ctx, owner, repo, job, installationToken)
	if err != nil {
		return errors.Join(refused, err)
	}
	if current == nil {
		log.Printf("Job %d: rerun already started", job.ID)
		return nil
	}
	return refused
}

type workflowRun struct {
	RunAttempt int    `json:"run_attempt"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	// HeadRepository is the repository the run's code and workflow come
	// from: a fork for a pull request from one, and null once that fork is
	// deleted.
	HeadRepository *struct {
		FullName string `json:"full_name"`
	} `json:"head_repository"`
}

func fetchRun(ctx context.Context, owner, repo string, runID int64, installationToken string) (*workflowRun, error) {
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/runs/%d", owner, repo, runID)
	resp, err := githubRequest(ctx, "GET", endpoint, installationToken)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return nil, &githubError{Status: resp.StatusCode, Body: string(respBody)}
	}
	var run workflowRun
	if err := json.NewDecoder(resp.Body).Decode(&run); err != nil {
		return nil, fmt.Errorf("decode run %d: %w", runID, err)
	}
	return &run, nil
}

// runSources remembers where each run comes from, which never changes for a
// run, so the jobs of one run (dozens, queued together) cost one lookup.
var runSources = &runSourceCache{sources: make(map[string]runSourceEntry), ttl: 6 * time.Hour, nowFunc: time.Now}

type runSourceCache struct {
	mu      sync.Mutex
	sources map[string]runSourceEntry
	ttl     time.Duration
	nowFunc func() time.Time
	group   singleflight.Group
}

type runSourceEntry struct {
	source    string
	fetchedAt time.Time
}

// lookupRunSource returns the full name of the repository the job's run
// comes from, or "" when GitHub no longer knows it. Failed lookups are not
// remembered.
func lookupRunSource(ctx context.Context, event WorkflowJobEvent) (string, error) {
	owner, repo, runID := event.Repository.Owner.Login, event.Repository.Name, event.WorkflowJob.RunID
	key := fmt.Sprintf("%s/%s#%d", owner, repo, runID)
	c := runSources
	c.mu.Lock()
	entry, ok := c.sources[key]
	c.mu.Unlock()
	if ok && c.nowFunc().Sub(entry.fetchedAt) < c.ttl {
		return entry.source, nil
	}

	// Shared by every job of the run waiting on it, so it must outlive the
	// first job's request.
	fetchCtx := context.WithoutCancel(ctx)
	result := c.group.DoChan(key, func() (any, error) {
		installationToken, err := getInstallationToken(fetchCtx, owner)
		if err != nil {
			return "", fmt.Errorf("get installation token: %w", err)
		}
		run, err := fetchRun(fetchCtx, owner, repo, runID, installationToken)
		var lookupErr *githubError
		if errors.As(err, &lookupErr) && lookupErr.Status == http.StatusNotFound {
			// A fresh run can be invisible briefly. Share one retry among its jobs.
			time.Sleep(5 * time.Second)
			run, err = fetchRun(fetchCtx, owner, repo, runID, installationToken)
			if err == nil {
				log.Printf("Run %s/%s#%d became visible after initial 404", owner, repo, runID)
			}
		}
		if err != nil {
			return "", fmt.Errorf("look up run %d: %w", runID, err)
		}
		source := ""
		if run.HeadRepository != nil {
			source = run.HeadRepository.FullName
		}
		now := c.nowFunc()
		c.mu.Lock()
		for key, entry := range c.sources {
			if now.Sub(entry.fetchedAt) >= c.ttl {
				delete(c.sources, key)
			}
		}
		c.sources[key] = runSourceEntry{source: source, fetchedAt: now}
		c.mu.Unlock()
		return source, nil
	})
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-result:
		if r.Err != nil {
			return "", r.Err
		}
		return r.Val.(string), nil
	}
}

const (
	runStatusCompleted     = "completed"
	runConclusionCancelled = "cancelled"
)

const (
	jobStatusQueued     = "queued"
	jobStatusInProgress = "in_progress"
	jobStatusCompleted  = "completed"
)

// jobStatus returns the job's status as GitHub reports it.
func jobStatus(ctx context.Context, owner, repo string, jobID int64) (string, error) {
	status, _, err := jobAssignment(ctx, owner, repo, jobID)
	return status, err
}

// jobAssignment returns the job's status and the id of the runner GitHub
// assigned it, 0 when none has been.
func jobAssignment(ctx context.Context, owner, repo string, jobID int64) (string, int64, error) {
	installationToken, err := getInstallationToken(ctx, owner)
	if err != nil {
		return "", 0, fmt.Errorf("get installation token: %w", err)
	}
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/jobs/%d", owner, repo, jobID)
	resp, err := githubRequest(ctx, "GET", endpoint, installationToken)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		respBody, _ := io.ReadAll(resp.Body)
		return "", 0, &githubError{Status: resp.StatusCode, Body: string(respBody)}
	}
	var job struct {
		Status   string `json:"status"`
		RunnerID *int64 `json:"runner_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		return "", 0, fmt.Errorf("decode job %d: %w", jobID, err)
	}
	if job.RunnerID == nil {
		return job.Status, 0, nil
	}
	return job.Status, *job.RunnerID, nil
}

// idleRunnerWithLabels reports whether an online runner that is not busy
// carries every one of the labels, so GitHub can still hand it a job asking for them.
func idleRunnerWithLabels(ctx context.Context, owner, repo string, labels []string) (bool, error) {
	installationToken, err := getInstallationToken(ctx, owner)
	if err != nil {
		return false, fmt.Errorf("get installation token: %w", err)
	}
	const perPage = 100
	for page := 1; ; page++ {
		endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/runners?per_page=%d&page=%d", owner, repo, perPage, page)
		resp, err := githubRequest(ctx, "GET", endpoint, installationToken)
		if err != nil {
			return false, err
		}
		if resp.StatusCode != http.StatusOK {
			respBody, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return false, &githubError{Status: resp.StatusCode, Body: string(respBody)}
		}
		var result struct {
			Runners []struct {
				Status string `json:"status"`
				Busy   bool   `json:"busy"`
				Labels []struct {
					Name string `json:"name"`
				} `json:"labels"`
			} `json:"runners"`
		}
		err = json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		if err != nil {
			return false, fmt.Errorf("decode runners: %w", err)
		}
		for _, runner := range result.Runners {
			if runner.Status != "online" || runner.Busy {
				continue
			}
			// GitHub matches runner labels without regard to case.
			names := map[string]bool{}
			for _, label := range runner.Labels {
				names[strings.ToLower(label.Name)] = true
			}
			if !slices.ContainsFunc(labels, func(label string) bool { return !names[strings.ToLower(label)] }) {
				return true, nil
			}
		}
		if len(result.Runners) < perPage {
			return false, nil
		}
	}
}

// A single-job rerun carries every other failure into the next attempt.
// Spend one attempt on the whole group only if every other failure also
// has a matching preemption. The triggering execution was already verified.
//
// The last failure needs no preemption when it started only after every other
// one had ended: that is a job reporting on the rest, which failed because they did.
func batchPreemptions(ctx context.Context, current *WorkflowJob, jobs []WorkflowJob) bool {
	if current.Conclusion != conclusionFailure {
		return false
	}
	report := reportingJob(jobs)
	var siblings []WorkflowJob
	for i, j := range jobs {
		if j.ID == current.ID || i == report {
			continue
		}
		switch j.Conclusion {
		case "success", "skipped", "neutral":
			continue
		case conclusionFailure:
			if j.RunAttempt != current.RunAttempt || !strings.HasPrefix(j.RunnerName, "gcrunner-") || j.StartedAt.IsZero() || j.CompletedAt.IsZero() {
				return false
			}
			siblings = append(siblings, j)
		default:
			return false
		}
	}
	if len(siblings) == 0 {
		return false
	}
	ok, err := jobsPreempted(ctx, siblings)
	if err != nil {
		log.Printf("Job %d: cannot verify sibling preemptions, rerunning individually: %v", current.ID, err)
		return false
	}
	return ok
}

// reportingJob returns the index of the failed job that started once every
// other failure had ended, or -1 when there is none.
func reportingJob(jobs []WorkflowJob) int {
	last := -1
	for i, j := range jobs {
		if j.Conclusion == conclusionFailure && (last < 0 || j.StartedAt.After(jobs[last].StartedAt)) {
			last = i
		}
	}
	for i, j := range jobs {
		if i == last || j.Conclusion != conclusionFailure {
			continue
		}
		if j.CompletedAt.IsZero() || j.CompletedAt.After(jobs[last].StartedAt) {
			return -1
		}
	}
	return last
}

// listedJob returns the matching execution (nil once replaced) and all
// latest jobs so a failure on a later page can veto a batch. A rerun of one job copies
// every job it leaves alone into the new attempt under a new id and attempt
// number, keeping the runner and start time, so a later attempt alone does not
// show this job was rerun, and the copy's id is the one GitHub will rerun.
func listedJob(ctx context.Context, owner, repo string, job WorkflowJob, installationToken string) (*WorkflowJob, []WorkflowJob, error) {
	var current *WorkflowJob
	var jobs []WorkflowJob
	// GitHub answers 502 after 10s, which larger pages of a rerun's jobs take.
	const perPage = 20
	for page := 1; ; page++ {
		endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/runs/%d/jobs?filter=latest&per_page=%d&page=%d", owner, repo, job.RunID, perPage, page)
		resp, err := githubRequest(ctx, "GET", endpoint, installationToken)
		if err != nil {
			return nil, nil, err
		}
		if resp.StatusCode != http.StatusOK {
			respBody, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return nil, nil, &githubError{Status: resp.StatusCode, Body: string(respBody)}
		}
		var result struct {
			Jobs []WorkflowJob `json:"jobs"`
		}
		err = json.NewDecoder(resp.Body).Decode(&result)
		resp.Body.Close()
		if err != nil {
			return nil, nil, fmt.Errorf("decode jobs of run %d: %w", job.RunID, err)
		}
		for _, candidate := range result.Jobs {
			if candidate.Name == job.Name && candidate.RunnerName == job.RunnerName && candidate.StartedAt.Equal(job.StartedAt) {
				current = &candidate
			}
		}
		jobs = append(jobs, result.Jobs...)
		if len(result.Jobs) < perPage {
			return current, jobs, nil
		}
	}
}

func githubRequest(ctx context.Context, method, endpoint, installationToken string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+installationToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	return githubClient.Do(req)
}

// failRun reports a job that can never start: a failed check on its commit
// carrying the reason, then a cancel of the run so it does not wait a day.
func failRun(ctx context.Context, owner, repo string, job WorkflowJob, reason error) error {
	installationToken, err := getInstallationToken(ctx, owner)
	if err != nil {
		return fmt.Errorf("get installation token: %w", err)
	}
	check, err := json.Marshal(map[string]any{
		"name":       "gcrunner",
		"head_sha":   job.HeadSHA,
		"status":     "completed",
		"conclusion": "failure",
		"output": map[string]string{
			"title":   job.Name + " cannot start",
			"summary": reason.Error() + ". Fix " + configPath + " or the runs-on label and re-run the workflow.",
		},
	})
	if err != nil {
		return err
	}
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/check-runs", owner, repo)
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(check))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+installationToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := githubClient.Do(req)
	if err := answered(resp, err, http.StatusCreated); err != nil {
		return fmt.Errorf("create check run: %w", err)
	}
	endpoint = fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/runs/%d/cancel", owner, repo, job.RunID)
	resp, err = githubRequest(ctx, "POST", endpoint, installationToken)
	if err := answered(resp, err, http.StatusAccepted, http.StatusConflict); err != nil {
		return fmt.Errorf("cancel run %d: %w", job.RunID, err)
	}
	return nil
}

// answered closes the response and returns a githubError unless its status is
// one of those given.
func answered(resp *http.Response, err error, statuses ...int) error {
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	for _, status := range statuses {
		if resp.StatusCode == status {
			return nil
		}
	}
	respBody, _ := io.ReadAll(resp.Body)
	return &githubError{Status: resp.StatusCode, Body: string(respBody)}
}
