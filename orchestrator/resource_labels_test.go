package function

import (
	"maps"
	"testing"
)

func TestRunnerResourceLabels(t *testing.T) {
	for name, c := range map[string]struct {
		env  string
		want map[string]string
	}{
		"unset":     {"", map[string]string{"gcrunner": "true"}},
		"extra":     {"cost-center=ci, team=platform", map[string]string{"gcrunner": "true", "cost-center": "ci", "team": "platform"}},
		"malformed": {"cost-center=ci,broken,=x", map[string]string{"gcrunner": "true", "cost-center": "ci"}},
		"reserved":  {"gcrunner=false", map[string]string{"gcrunner": "true"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("GCRUNNER_RESOURCE_LABELS", c.env)
			if got := runnerResourceLabels(); !maps.Equal(got, c.want) {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestRunnerVMAndBootDiskCarryResourceLabels(t *testing.T) {
	t.Setenv("GCRUNNER_RESOURCE_LABELS", "cost-center=ci")
	instance := runnerInstance("gcrunner-7-42", "us-central1-a", "n2d-standard-2", &RunnerLabels{Disk: "60gb", DiskType: "pd-balanced"}, "", "")
	if instance.Labels["cost-center"] != "ci" || instance.Labels["gcrunner"] != "true" {
		t.Fatalf("instance labels %v", instance.Labels)
	}
	if disk := instance.Disks[0].InitializeParams.Labels; disk["cost-center"] != "ci" || disk["gcrunner"] != "true" {
		t.Fatalf("boot disk labels %v", disk)
	}
}
