package function

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	compute "cloud.google.com/go/compute/apiv1"
	computepb "cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	poolRunID       = "pool"
	standbyPath     = "/task/standby"
	standbyLabelKey = "gcrunner-standby"
)

func isPooledJob(job *JobLabels) bool {
	return job != nil && job.RunID == poolRunID
}

func poolLabelString(labels []string) string {
	prefix := labelRunID + "=" + poolRunID
	for _, l := range labels {
		if l == prefix || strings.HasPrefix(l, prefix+"/") {
			return l
		}
	}
	return ""
}

func standbyPresetSlug(job *JobLabels) string {
	raw := job.Runner
	if raw == "" {
		raw = job.Settings[labelMachine]
	}
	if raw == "" {
		raw = "default"
	}
	var b strings.Builder
	for _, r := range strings.ToLower(raw) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		slug = "default"
	}
	if len(slug) > 26 {
		slug = strings.TrimRight(slug[:26], "-")
	}
	return slug
}

// standbyPoolKey names one repository's standby pool for a pool label. GitHub
// gives a standby only jobs of its own repository with exactly its label, while
// the queue and project are shared and the readable preset is shortened, so the
// key carries a hash of both. The hash stays at 8 characters because the VM name
// built from the key is at Compute Engine's 63-character limit.
func standbyPoolKey(repository Repository, labels []string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(repository.FullName + "\n" + poolLabelString(labels))))
	return fmt.Sprintf("%s-%x", standbyPresetSlug(parseJobLabels(labels)), sum[:4])
}

// checkPoolAllowed refuses pooled runners where a fork's workflow could reach
// one. GitHub, not gcrunner, assigns jobs to a registered runner, so a fork's job
// asking for the pool label can start on it before its source is checked. Only a
// private repository that runs no workflows from forks rules that out, and one
// whose setting cannot be read is refused too.
func checkPoolAllowed(ctx context.Context, repository Repository) error {
	const advice = "use gcrunner=${{ github.run_id }} instead of gcrunner=pool"
	if !repository.Private {
		return fmt.Errorf("%w: pooled runners are only available in private repositories, since a fork's job could take one; %s", errConfiguration, advice)
	}
	allowed, err := forkWorkflowsLookup(ctx, repository.Owner.Login, repository.Name)
	var ghErr *githubError
	if errors.As(err, &ghErr) && !strings.Contains(ghErr.Body, "rate limit") &&
		(ghErr.Status == http.StatusForbidden || ghErr.Status == http.StatusNotFound) {
		return fmt.Errorf("%w: pooled runners need proof that %s runs no workflows from forks, but its setting could not be read (%v); %s",
			errConfiguration, repository.FullName, err, advice)
	}
	if err != nil {
		return fmt.Errorf("read fork workflow setting of %s: %w", repository.FullName, err)
	}
	if allowed {
		return fmt.Errorf("%w: %s runs workflows from fork pull requests, and a fork's job could take a pooled runner; turn that setting off or %s",
			errConfiguration, repository.FullName, advice)
	}
	return nil
}

// forkWorkflowsAllowed reports whether a private repository runs workflows from
// fork pull requests.
func forkWorkflowsAllowed(ctx context.Context, owner, repo string) (bool, error) {
	installationToken, err := getInstallationToken(ctx, owner)
	if err != nil {
		return false, fmt.Errorf("get installation token: %w", err)
	}
	endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/permissions/fork-pr-workflows-private-repos", owner, repo)
	resp, err := githubRequest(ctx, http.MethodGet, endpoint, installationToken)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return false, err
	}
	if resp.StatusCode != http.StatusOK {
		return false, &githubError{Status: resp.StatusCode, Body: string(body)}
	}
	var settings struct {
		Run *bool `json:"run_workflows_from_fork_pull_requests"`
	}
	if err := json.Unmarshal(body, &settings); err != nil {
		return false, fmt.Errorf("decode fork workflow setting: %w", err)
	}
	if settings.Run == nil {
		return false, errors.New("GitHub's answer has no run_workflows_from_fork_pull_requests")
	}
	return *settings.Run, nil
}

func warmStandbyTTL() time.Duration {
	raw := strings.TrimSpace(os.Getenv("GCRUNNER_WARM_STANDBY_TTL"))
	if raw == "" || raw == "0" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("Invalid GCRUNNER_WARM_STANDBY_TTL=%q; warm standby disabled", raw)
		return 0
	}
	return d
}

func warmStandbyMax() int {
	raw := strings.TrimSpace(os.Getenv("GCRUNNER_WARM_STANDBY_MAX"))
	if raw == "" {
		return 1
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 1
	}
	return n
}

// warmStandbyWindowActive reports whether warm standby pre-warming is permitted
// at now. Supported formats:
//   - "" or "always": enabled 24/7
//   - "mon-fri:08:00-19:00:America/New_York": weekday window in an IANA timezone
func warmStandbyWindowActive(now time.Time) bool {
	spec := strings.TrimSpace(os.Getenv("GCRUNNER_WARM_STANDBY_WINDOW"))
	if spec == "" || strings.EqualFold(spec, "always") {
		return true
	}
	parts := strings.SplitN(spec, ":", 3)
	if len(parts) != 3 {
		log.Printf("Invalid GCRUNNER_WARM_STANDBY_WINDOW=%q; warm standby disabled", spec)
		return false
	}
	daysSpec, rest := strings.ToLower(parts[0]), parts[1]+":"+parts[2]
	// Split HH:MM-HH:MM from IANA timezone (which contains no colons).
	lastColon := strings.LastIndex(rest, ":")
	if lastColon <= 0 {
		log.Printf("Invalid GCRUNNER_WARM_STANDBY_WINDOW=%q; warm standby disabled", spec)
		return false
	}
	hoursSpec, tzName := rest[:lastColon], rest[lastColon+1:]
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		log.Printf("Invalid timezone in GCRUNNER_WARM_STANDBY_WINDOW=%q: %v", spec, err)
		return false
	}
	local := now.In(loc)
	switch daysSpec {
	case "mon-fri":
		if local.Weekday() == time.Saturday || local.Weekday() == time.Sunday {
			return false
		}
	case "all", "sun-sat":
		// every day
	default:
		log.Printf("Unsupported day spec in GCRUNNER_WARM_STANDBY_WINDOW=%q", spec)
		return false
	}
	startStr, endStr, ok := strings.Cut(hoursSpec, "-")
	if !ok {
		return false
	}
	startMin, err1 := parseClockMinutes(startStr)
	endMin, err2 := parseClockMinutes(endStr)
	if err1 != nil || err2 != nil {
		return false
	}
	curMin := local.Hour()*60 + local.Minute()
	return curMin >= startMin && curMin < endMin
}

func parseClockMinutes(s string) (int, error) {
	hStr, mStr, ok := strings.Cut(s, ":")
	if !ok {
		return 0, errors.New("missing colon")
	}
	h, err := strconv.Atoi(hStr)
	if err != nil || h < 0 || h > 24 {
		return 0, errors.New("invalid hour")
	}
	m, err := strconv.Atoi(mStr)
	if err != nil || m < 0 || m > 59 {
		return 0, errors.New("invalid minute")
	}
	return h*60 + m, nil
}

func warmStandbyEnabled(now time.Time) bool {
	return warmStandbyTTL() > 0 && warmStandbyWindowActive(now)
}

// Indirections for deterministic tests.
var (
	warmPoolNow         = time.Now
	forkWorkflowsLookup = forkWorkflowsAllowed
	standbyPollDelays   = []time.Duration{1500 * time.Millisecond, 2500 * time.Millisecond}
	poolRunnersLookup   = listPoolRunners
	standbyVMsLookup    = listActiveStandbyVMs
	mintStandbyJIT      = generateJITConfig
	provisionStandbyVM  = createStandbyRunnerInstance
)

// enqueueStandby schedules at most one standby check per repository and pool label
// per 60-second bucket so bursts of concurrent jobs cannot spawn multiple standby VMs.
func enqueueStandby(ctx context.Context, body []byte, repository Repository, labels []string) error {
	now := warmPoolNow()
	name := fmt.Sprintf("standby-%s-%d", standbyPoolKey(repository, labels), now.Unix()/60)
	err := schedule(ctx, standbyPath, body, name, now)
	if status.Code(err) == codes.AlreadyExists {
		return nil
	}
	return err
}

// standbyHandledJob checks whether a warm standby runner already picked up
// (or is about to pick up) a pooled job. Checking job status first catches the
// fast path where a standby grabbed the job before this Cloud Task ran (making
// the standby busy and invisible to an idle-runner scan).
func standbyHandledJob(ctx context.Context, event WorkflowJobEvent, job *JobLabels) (bool, error) {
	if !isPooledJob(job) {
		return false, nil
	}
	poolLabel := poolLabelString(event.WorkflowJob.Labels)
	if poolLabel == "" {
		return false, nil
	}
	owner, repo, id := event.Repository.Owner.Login, event.Repository.Name, event.WorkflowJob.ID
	if state, err := queuedJobStatus(ctx, owner, repo, id); err == nil {
		if state == jobStatusInProgress || state == jobStatusCompleted {
			log.Printf("Job %d: already picked up by warm standby runner (status=%s); skipping VM creation", id, state)
			return true, nil
		}
	}
	idleCount, _, err := poolRunnersLookup(ctx, owner, repo, poolLabel)
	if err != nil {
		log.Printf("Job %d: could not inspect pool runners (%v); provisioning normally", id, err)
		return false, nil
	}
	hasStandby := idleCount > 0
	if !hasStandby {
		// A standby may have just flipped busy=true milliseconds before GitHub
		// updated the job's status from queued to in_progress. Only wait when a
		// standby VM for this preset actually exists in GCE (0ms penalty when cold).
		if vmNames, vmErr := standbyVMsLookup(ctx, standbyPoolKey(event.Repository, event.WorkflowJob.Labels)); vmErr == nil && len(vmNames) > 0 {
			hasStandby = true
		}
	}
	if !hasStandby {
		return false, nil
	}
	for _, wait := range standbyPollDelays {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(wait):
		}
		state, err := queuedJobStatus(ctx, owner, repo, id)
		if err != nil {
			log.Printf("Job %d: could not check status while waiting on warm standby: %v", id, err)
			return false, nil
		}
		if state == jobStatusInProgress || state == jobStatusCompleted {
			log.Printf("Job %d: picked up by warm standby runner (status=%s); skipping VM creation", id, state)
			return true, nil
		}
	}
	log.Printf("Job %d: still queued after warm standby wait; provisioning a fresh VM", id)
	return false, nil
}

// handleStandby maintains up to GCRUNNER_WARM_STANDBY_MAX idle ephemeral VMs
// for a pooled runner preset while activity is occurring inside the window.
func handleStandby(ctx context.Context, event WorkflowJobEvent) error {
	ttl := warmStandbyTTL()
	if ttl <= 0 || !warmStandbyWindowActive(warmPoolNow()) {
		return nil
	}
	job := parseJobLabels(event.WorkflowJob.Labels)
	if !isPooledJob(job) {
		return nil
	}
	poolLabel := poolLabelString(event.WorkflowJob.Labels)
	if poolLabel == "" {
		return nil
	}
	if err := checkPoolAllowed(ctx, event.Repository); err != nil {
		if errors.Is(err, errConfiguration) {
			log.Printf("Job %d: no standby: %v", event.WorkflowJob.ID, err)
			return nil
		}
		return err
	}
	if err := checkRunSource(ctx, event); err != nil {
		return err
	}
	labels, err := resolveJob(ctx, event, job)
	if err != nil {
		return err
	}
	owner, repo := event.Repository.Owner.Login, event.Repository.Name
	pool := standbyPoolKey(event.Repository, event.WorkflowJob.Labels)

	idleRunners, busyNames, err := poolRunnersLookup(ctx, owner, repo, poolLabel)
	if err != nil {
		return fmt.Errorf("list pool runners for %s: %w", pool, err)
	}
	vmNames, err := standbyVMsLookup(ctx, pool)
	if err != nil {
		return fmt.Errorf("list standby VMs for %s: %w", pool, err)
	}
	nonBusyVMs := 0
	for _, name := range vmNames {
		if !busyNames[name] {
			nonBusyVMs++
		}
	}
	available := max(idleRunners, nonBusyVMs)
	if available >= warmStandbyMax() {
		log.Printf("Standby pool %s already has %d available (idle=%d, booting/ready VMs=%d); skipping",
			pool, available, idleRunners, nonBusyVMs)
		return nil
	}

	instanceName := fmt.Sprintf("gcrunner-standby-%s-%d", pool, warmPoolNow().Unix())
	jitConfig, err := mintStandbyJIT(ctx, owner, repo, instanceName, event.WorkflowJob.Labels)
	if err != nil {
		return fmt.Errorf("generate standby JIT config %s: %w", instanceName, err)
	}
	if err := provisionStandbyVM(ctx, labels, instanceName, jitConfig, owner, repo, pool, ttl); err != nil {
		if rmErr := removeIdleRunner(ctx, owner, repo, instanceName); rmErr != nil {
			log.Printf("Could not remove standby runner registration %s after failed VM creation: %v", instanceName, rmErr)
		}
		return err
	}
	log.Printf("Pre-warmed standby VM %s for pool %s (idle TTL %s)", instanceName, pool, ttl)
	return nil
}

// listPoolRunners returns the count of online idle runners advertising poolLabel
// and the set of currently busy runner names in the repository.
func listPoolRunners(ctx context.Context, owner, repo, poolLabel string) (int, map[string]bool, error) {
	installationToken, err := getInstallationToken(ctx, owner)
	if err != nil {
		return 0, nil, fmt.Errorf("get installation token: %w", err)
	}
	busyNames := map[string]bool{}
	idleCount := 0
	const perPage = 100
	for page := 1; ; page++ {
		endpoint := fmt.Sprintf("https://api.github.com/repos/%s/%s/actions/runners?per_page=%d&page=%d", owner, repo, perPage, page)
		resp, err := githubRequest(ctx, "GET", endpoint, installationToken)
		if err != nil {
			return 0, nil, err
		}
		if resp.StatusCode != http.StatusOK {
			respBody, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return 0, nil, &githubError{Status: resp.StatusCode, Body: string(respBody)}
		}
		var result struct {
			Runners []struct {
				Name   string `json:"name"`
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
			return 0, nil, fmt.Errorf("decode runners: %w", err)
		}
		for _, r := range result.Runners {
			if r.Busy {
				busyNames[r.Name] = true
				continue
			}
			if r.Status != "online" {
				continue
			}
			for _, l := range r.Labels {
				if l.Name == poolLabel {
					idleCount++
					break
				}
			}
		}
		if len(result.Runners) < perPage {
			break
		}
	}
	return idleCount, busyNames, nil
}

// listActiveStandbyVMs returns names of non-terminating GCE standby VMs in pool.
func listActiveStandbyVMs(ctx context.Context, pool string) ([]string, error) {
	client, err := compute.NewInstancesRESTClient(ctx, computeOptions...)
	if err != nil {
		return nil, fmt.Errorf("create compute client: %w", err)
	}
	defer client.Close()

	it := client.AggregatedList(ctx, &computepb.AggregatedListInstancesRequest{
		Project: os.Getenv("GCP_PROJECT"),
		Filter:  proto.String(fmt.Sprintf(`labels.%s = %q`, standbyLabelKey, pool)),
	})
	var names []string
	for {
		scope, err := it.Next()
		if err == iterator.Done {
			return names, nil
		}
		if err != nil {
			return nil, fmt.Errorf("list standby VMs for %s: %w", pool, err)
		}
		for _, inst := range scope.Value.GetInstances() {
			switch inst.GetStatus() {
			case "PROVISIONING", "STAGING", "RUNNING":
				names = append(names, inst.GetName())
			}
		}
	}
}

type vmCreateOptions struct {
	idleTimeoutSeconds int
	extraLabels        map[string]string
	maxRunDuration     time.Duration
}

// createStandbyRunnerInstance creates a standby VM that waits up to ttl for a
// job and then lives as long as any runner VM does for it.
func createStandbyRunnerInstance(ctx context.Context, labels *RunnerLabels, instanceName, jitConfig, owner, repo, pool string, ttl time.Duration) error {
	opts := vmCreateOptions{
		idleTimeoutSeconds: max(int(ttl.Seconds()), 60),
		extraLabels:        map[string]string{standbyLabelKey: pool},
		maxRunDuration:     ttl + lifetime(labels.Timeout),
	}
	// A standby belongs to no run, so it is never a rerun with zones to avoid.
	return createRunnerInstanceWithOptions(ctx, labels, instanceName, 1, jitConfig, owner, repo, opts)
}
