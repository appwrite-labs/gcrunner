package function

import (
	"context"
	"fmt"
	"iter"
	"log"
	"math"
	"math/rand/v2"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	compute "cloud.google.com/go/compute/apiv1"
	computepb "cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

const (
	// A reclaim counts half as much after this long.
	reclaimHalfLife = 12 * time.Hour

	// Every zone starts with this many reclaims, so that one or two of them
	// barely move the shares.
	reclaimPrior = 3

	// evenShare of the jobs is spread evenly whatever the reclaims say. It
	// keeps every zone in use, so one that recovers is noticed.
	evenShare = 0.1

	reclaimTimeout = 30 * time.Second
)

// Reclaim is one spot VM Google took back.
type Reclaim struct {
	instance string
	zone     string
	at       time.Time
}

// ReclaimCache holds the reclaims Compute Engine still lists, about two weeks
// of them. Reads never wait: a stale list is refreshed in the background.
type ReclaimCache struct {
	mu        sync.Mutex
	reclaims  []Reclaim
	fetchedAt time.Time
	triedAt   time.Time
	loading   bool
	ttl       time.Duration
	maxAge    time.Duration
	nowFunc   func() time.Time
	load      func(ctx context.Context) ([]Reclaim, error)
}

var reclaimCache = &ReclaimCache{
	ttl:     1 * time.Minute,
	maxAge:  1 * time.Hour,
	nowFunc: time.Now,
	load:    listReclaims,
}

// recent is the last list read, or nil when there is none young enough to
// trust, which leaves the zones in their even rotation.
func (c *ReclaimCache) recent() []Reclaim {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.nowFunc()
	if !c.loading && now.Sub(c.triedAt) >= c.ttl {
		c.loading = true
		c.triedAt = now
		go c.refresh()
	}
	if now.Sub(c.fetchedAt) >= c.maxAge {
		return nil
	}
	return c.reclaims
}

// add records a reclaim found before the next refresh, so that the rerun it
// causes already knows about it. Without a list to trust it starts a new one.
func (c *ReclaimCache) add(reclaim Reclaim) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now := c.nowFunc(); now.Sub(c.fetchedAt) >= c.maxAge {
		c.reclaims = nil
		c.fetchedAt = now
	}
	if !slices.ContainsFunc(c.reclaims, func(known Reclaim) bool { return known.instance == reclaim.instance }) {
		c.reclaims = append(slices.Clone(c.reclaims), reclaim)
	}
}

func (c *ReclaimCache) refresh() {
	ctx, cancel := context.WithTimeout(context.Background(), reclaimTimeout)
	defer cancel()
	reclaims, err := c.load(ctx)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.loading = false
	if err != nil {
		log.Printf("Could not read spot reclaims, keeping the previous list: %v", err)
		return
	}
	c.reclaims = reclaims
	c.fetchedAt = c.nowFunc()
}

func listReclaims(ctx context.Context) ([]Reclaim, error) {
	if os.Getenv("GCP_PROJECT") == "" {
		return nil, nil
	}
	var reclaims []Reclaim
	for operation, err := range preemptions(ctx) {
		if err != nil {
			return nil, err
		}
		at, err := time.Parse(time.RFC3339Nano, operation.GetInsertTime())
		if err != nil {
			return nil, fmt.Errorf("parse preemption time %q: %w", operation.GetInsertTime(), err)
		}
		reclaims = append(reclaims, newReclaim(operation, at))
	}
	return reclaims, nil
}

// newReclaim reads the VM from a target link that ends in
// zones/<zone>/instances/<instance>.
func newReclaim(operation *computepb.Operation, at time.Time) Reclaim {
	target := operation.GetTargetLink()
	return Reclaim{instance: path.Base(target), zone: path.Base(path.Dir(path.Dir(target))), at: at}
}

// preemptions walks every preemption Compute Engine still lists in the project.
func preemptions(ctx context.Context) iter.Seq2[*computepb.Operation, error] {
	return func(yield func(*computepb.Operation, error) bool) {
		client, err := compute.NewGlobalOperationsRESTClient(ctx, computeOptions...)
		if err != nil {
			yield(nil, fmt.Errorf("create compute client: %w", err))
			return
		}
		defer client.Close()

		it := client.AggregatedList(ctx, &computepb.AggregatedListGlobalOperationsRequest{
			Project: os.Getenv("GCP_PROJECT"),
			Filter:  proto.String(fmt.Sprintf("operationType = %q", preemptedOperation)),
		})
		for {
			scope, err := it.Next()
			if err == iterator.Done {
				return
			}
			if err != nil {
				yield(nil, fmt.Errorf("list preemptions: %w", err))
				return
			}
			for _, operation := range scope.Value.GetOperations() {
				if !yield(operation, nil) {
					return
				}
			}
		}
	}
}

// orderZones is the order in which a job tries its zones. Spot VMs draw it by
// chance, in favour of zones with few recent reclaims, and a rerun leaves zones
// that already took a VM from its run for last. Without a reclaim in any of
// the zones, and for on-demand VMs, the zones rotate evenly.
func orderZones(ctx context.Context, zones []string, spot bool, instanceName string, attempt int) []string {
	rotated := rotate(zones, nextZoneOffset())
	if !spot || len(zones) < 2 {
		return rotated
	}
	reclaims := reclaimCache.recent()
	shares := zoneShares(zones, reclaims, reclaimCache.nowFunc())
	recordZoneShares(ctx, shares)

	run := instanceName[:strings.LastIndex(instanceName, "-")+1]
	reclaimed := map[string]bool{}
	lost := map[string]bool{}
	for _, reclaim := range reclaims {
		reclaimed[reclaim.zone] = true
		if attempt > 1 && run != "" && strings.HasPrefix(reclaim.instance, run) {
			lost[reclaim.zone] = true
		}
	}
	ranked := false
	for _, zone := range zones {
		ranked = ranked || reclaimed[zone]
	}
	if !ranked {
		return rotated
	}

	var order, last []string
	for _, zone := range drawZones(rotated, shares) {
		if lost[zone] {
			last = append(last, zone)
		} else {
			order = append(order, zone)
		}
	}
	return append(order, last...)
}

// zoneShares is the chance of each zone to be tried first.
func zoneShares(zones []string, reclaims []Reclaim, now time.Time) map[string]float64 {
	counts := make(map[string]float64, len(zones))
	for _, zone := range zones {
		counts[zone] = reclaimPrior
	}
	for _, reclaim := range reclaims {
		if _, ok := counts[reclaim.zone]; ok {
			age := max(now.Sub(reclaim.at), 0)
			counts[reclaim.zone] += math.Exp2(-age.Hours() / reclaimHalfLife.Hours())
		}
	}

	total := 0.0
	for _, count := range counts {
		total += 1 / (count * count)
	}
	shares := make(map[string]float64, len(counts))
	for zone, count := range counts {
		shares[zone] = evenShare/float64(len(counts)) + (1-evenShare)/(count*count)/total
	}
	return shares
}

// drawZones orders zones by repeated weighted draws without replacement.
func drawZones(zones []string, shares map[string]float64) []string {
	left := append([]string{}, zones...)
	order := make([]string, 0, len(zones))
	for len(left) > 0 {
		total := 0.0
		for _, zone := range left {
			total += shares[zone]
		}
		pick := len(left) - 1
		point := rand.Float64() * total
		for i, zone := range left {
			if point -= shares[zone]; point < 0 {
				pick = i
				break
			}
		}
		order = append(order, left[pick])
		left = append(left[:pick], left[pick+1:]...)
	}
	return order
}
