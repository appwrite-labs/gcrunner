package function

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	computepb "cloud.google.com/go/compute/apiv1/computepb"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/api/option"
)

func reclaimed(zone, instance string, times int, at time.Time) []Reclaim {
	return slices.Repeat([]Reclaim{{instance: instance, zone: zone, at: at}}, times)
}

func seedReclaims(t *testing.T, reclaims []Reclaim) {
	t.Helper()
	original := reclaimCache
	now := time.Now()
	reclaimCache = &ReclaimCache{reclaims: reclaims, fetchedAt: now, triedAt: now, ttl: time.Hour, maxAge: time.Hour, nowFunc: time.Now}
	t.Cleanup(func() { reclaimCache = original })
}

// firstZones creates jobs VMs and counts the zone each one tried first.
func firstZones(t *testing.T, jobs int, instance string, attempt int, labels *RunnerLabels) map[string]int {
	t.Helper()
	first := map[string]int{}
	withInsert(t, func(_ context.Context, zone string, _ *computepb.Instance) error {
		first[zone]++
		return nil
	})
	for range jobs {
		if err := createRunnerInstance(context.Background(), labels, instance, attempt, "jit", "owner", "repo"); err != nil {
			t.Fatal(err)
		}
	}
	return first
}

func spotLabels(zones string) *RunnerLabels {
	return &RunnerLabels{Zone: zones, Machine: "n2-standard-2", MachineMode: machineModeExact, Spot: true}
}

func TestZoneSharesFollowRecentReclaims(t *testing.T) {
	now := time.Now()
	zones := []string{"zone-a", "zone-b"}
	tests := []struct {
		name     string
		reclaims []Reclaim
		wantA    float64
	}{
		{"no reclaims", nil, 0.5},
		{"other zones do not count", reclaimed("zone-x", "vm", 50, now), 0.5},
		{"equal reclaims", append(reclaimed("zone-a", "vm", 9, now), reclaimed("zone-b", "vm", 9, now)...), 0.5},
		{"one reclaim moves little", reclaimed("zone-a", "vm", 1, now), 0.05 + 0.9*9/25},
		{"many reclaims leave a small share", reclaimed("zone-a", "vm", 1000, now), 0.05},
		{"a reclaim halves with its half-life", reclaimed("zone-a", "vm", 6, now.Add(-reclaimHalfLife)), 0.05 + 0.9*0.2},
		{"old reclaims fade", reclaimed("zone-a", "vm", 20, now.Add(-10*24*time.Hour)), 0.5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shares := zoneShares(zones, tt.reclaims, now)
			if math.Abs(shares["zone-a"]-tt.wantA) > 0.001 {
				t.Errorf("zone-a has share %.4f, want %.4f", shares["zone-a"], tt.wantA)
			}
			if sum := shares["zone-a"] + shares["zone-b"]; math.Abs(sum-1) > 1e-9 {
				t.Errorf("shares add up to %f", sum)
			}
		})
	}
}

func TestSpotJobsFavourZonesWithFewReclaims(t *testing.T) {
	seedReclaims(t, reclaimed("zone-a", "gcrunner-1-1", 20, time.Now()))
	first := firstZones(t, 2000, "gcrunner-7-42", 1, spotLabels("zone-a+zone-b"))
	if first["zone-a"] < 50 || first["zone-a"] > 250 {
		t.Errorf("the reclaimed zone started %d of 2000 jobs, want about 130", first["zone-a"])
	}
}

func TestOnDemandJobsIgnoreReclaims(t *testing.T) {
	seedReclaims(t, reclaimed("zone-a", "gcrunner-7-41", 20, time.Now()))
	labels := spotLabels("zone-a+zone-b")
	labels.Spot = false
	if first := firstZones(t, 10, "gcrunner-7-42", 1, labels); first["zone-a"] != 5 {
		t.Errorf("zone-a started %d of 10 on-demand jobs, want 5", first["zone-a"])
	}
}

func TestARerunLeavesTheZoneThatReclaimedItsVM(t *testing.T) {
	now := time.Now()
	seedReclaims(t, append(reclaimed("zone-a", "gcrunner-7-41", 1, now), reclaimed("zone-b", "gcrunner-70-1", 30, now)...))
	if first := firstZones(t, 200, "gcrunner-7-42", 2, spotLabels("zone-a+zone-b")); first["zone-a"] != 0 {
		t.Errorf("%d of 200 reruns went back to the zone that reclaimed their run's VM", first["zone-a"])
	}
	if first := firstZones(t, 200, "gcrunner-7-42", 1, spotLabels("zone-a+zone-b")); first["zone-a"] < 150 {
		t.Errorf("%d of 200 first attempts started in the better zone, want about 190", first["zone-a"])
	}
	if first := firstZones(t, 5, "gcrunner-7-42", 2, spotLabels("zone-a")); first["zone-a"] != 5 {
		t.Errorf("the only allowed zone started %d of 5 jobs", first["zone-a"])
	}
}

func TestAPreemptedJobsReclaimIsKnownToItsRerun(t *testing.T) {
	seedReclaims(t, nil)
	failedJob(t, 1, &github{rerunStatus: http.StatusCreated}, jobStart.Add(5*time.Minute))
	reclaims := reclaimCache.recent()
	if len(reclaims) != 1 || reclaims[0].instance != "gcrunner-7-42" || reclaims[0].zone != "us-central1-a" {
		t.Errorf("got %+v, want the reclaim of gcrunner-7-42 once", reclaims)
	}
}

func TestAConfirmedReclaimCountsWithoutAList(t *testing.T) {
	now := time.Now()
	for name, fetchedAt := range map[string]time.Time{"never read": {}, "too old": now.Add(-2 * time.Hour)} {
		cache := &ReclaimCache{
			reclaims:  reclaimed("zone-b", "old", 1, now),
			fetchedAt: fetchedAt,
			triedAt:   now,
			ttl:       time.Minute,
			maxAge:    time.Hour,
			nowFunc:   func() time.Time { return now },
		}
		cache.add(Reclaim{instance: "gcrunner-7-42", zone: "zone-a", at: now})
		if got := cache.recent(); len(got) != 1 || got[0].instance != "gcrunner-7-42" {
			t.Errorf("%s: got %+v, want the confirmed reclaim alone", name, got)
		}
	}
}

func TestQuotaErrorsMoveOnToAnotherRegion(t *testing.T) {
	zoneOffset.Store(0)
	var tried []string
	withInsert(t, func(_ context.Context, zone string, _ *computepb.Instance) error {
		tried = append(tried, zone)
		if zone == "west1-b" {
			return errQuota
		}
		return errStockout
	})
	labels := &RunnerLabels{Zone: "west1-b+west1-c+west4-a+west4-b", Machine: "n2-standard-2", MachineMode: machineModeExact}
	if err := createRunnerInstance(context.Background(), labels, "vm", 1, "jit", "owner", "repo"); err == nil {
		t.Fatal("expected an error with no zone taking the job")
	}
	if want := []string{"west1-b", "west4-a", "west4-b", "west1-c"}; !slices.Equal(tried, want) {
		t.Errorf("tried %v, want %v", tried, want)
	}
}

func TestEveryZoneIsStillTriedWhenRanked(t *testing.T) {
	seedReclaims(t, reclaimed("zone-a", "gcrunner-7-41", 5, time.Now()))
	var tried []string
	withInsert(t, func(_ context.Context, zone string, _ *computepb.Instance) error {
		tried = append(tried, zone)
		return errQuota
	})
	if err := createRunnerInstance(context.Background(), spotLabels("zone-a+zone-b+zone-c"), "gcrunner-7-42", 2, "jit", "owner", "repo"); err == nil {
		t.Fatal("expected an error with every zone out of quota")
	}
	if len(tried) != 3 || tried[2] != "zone-a" {
		t.Errorf("tried %v, want all three zones with zone-a last", tried)
	}
}

func TestReclaimsAreReadFromCompute(t *testing.T) {
	t.Setenv("GCP_PROJECT", "p")
	originalOptions := computeOptions
	t.Cleanup(func() { computeOptions = originalOptions })
	computeOptions = []option.ClientOption{option.WithEndpoint(operations(t, jobEnd).URL), option.WithoutAuthentication()}

	reclaims, err := listReclaims(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(reclaims) != 2 || reclaims[1].instance != "gcrunner-7-42" || reclaims[1].zone != "us-central1-a" || !reclaims[1].at.Equal(jobEnd) {
		t.Errorf("got %+v", reclaims)
	}

	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error": {"message": "denied"}}`, http.StatusForbidden)
	}))
	t.Cleanup(broken.Close)
	computeOptions = []option.ClientOption{option.WithEndpoint(broken.URL), option.WithoutAuthentication()}
	if _, err := listReclaims(context.Background()); err == nil {
		t.Error("expected an error when Compute refuses the list")
	}
}

func TestJobsNeverWaitForReclaims(t *testing.T) {
	now := time.Now()
	loads := make(chan struct{})
	results := make(chan error)
	cache := &ReclaimCache{
		ttl:     5 * time.Minute,
		maxAge:  time.Hour,
		nowFunc: func() time.Time { return now },
		load: func(context.Context) ([]Reclaim, error) {
			loads <- struct{}{}
			return reclaimed("zone-a", "vm", 1, now), <-results
		},
	}
	settle := func() {
		t.Helper()
		for range 1000 {
			cache.mu.Lock()
			loading := cache.loading
			cache.mu.Unlock()
			if !loading {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("the refresh did not finish")
	}

	for range 3 {
		if got := cache.recent(); got != nil {
			t.Fatalf("got %v before the first read finished", got)
		}
	}
	<-loads
	results <- nil
	settle()
	if got := cache.recent(); len(got) != 1 {
		t.Fatalf("got %v after the read finished", got)
	}

	now = now.Add(6 * time.Minute)
	if got := cache.recent(); len(got) != 1 {
		t.Fatalf("got %v while refreshing", got)
	}
	<-loads
	results <- errors.New("unavailable")
	settle()
	if got := cache.recent(); len(got) != 1 {
		t.Fatalf("got %v after one failed refresh", got)
	}

	now = now.Add(time.Hour)
	if got := cache.recent(); got != nil {
		t.Fatalf("got %v from a list that is over an hour old", got)
	}
	<-loads
	results <- nil
	settle()
}

func TestZoneSharesAreReported(t *testing.T) {
	collect := collectMetrics(t)
	seedReclaims(t, reclaimed("zone-b", "gcrunner-1-1", 1000, time.Now()))
	firstZones(t, 1, "gcrunner-7-42", 1, spotLabels("zone-b+zone-a"))

	got := map[string]float64{}
	for _, scope := range collect().ScopeMetrics {
		for _, m := range scope.Metrics {
			if gauge, ok := m.Data.(metricdata.Gauge[float64]); ok && m.Name == "gcrunner.zone.share" {
				for _, point := range gauge.DataPoints {
					zone, _ := point.Attributes.Value(attributeZone)
					pool, _ := point.Attributes.Value(attributePool)
					got[pool.AsString()+" "+zone.AsString()] = math.Round(point.Value*100) / 100
				}
			}
		}
	}
	want := map[string]float64{"zone-a+zone-b zone-a": 0.95, "zone-a+zone-b zone-b": 0.05}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
