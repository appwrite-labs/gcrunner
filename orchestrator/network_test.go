package function

import "testing"

// Exercise the Compute Engine request, including the default when unset.
func TestRunnerNetwork(t *testing.T) {
	const network = "projects/test-project/global/networks/default"
	const subnet = "projects/test-project/regions/us-east4/subnetworks/default"
	for _, tc := range []struct {
		name       string
		network    string
		subnetwork string
	}{
		{name: "defaults"},
		{name: "custom VPC", network: network, subnetwork: subnet},
		{name: "subnet only", subnetwork: subnet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GCRUNNER_NETWORK", tc.network)
			t.Setenv("GCRUNNER_SUBNETWORK", tc.subnetwork)
			vm := runnerInstance("runner", "us-east4-b", "c4d-standard-16", &RunnerLabels{}, "startup", "jit")
			if len(vm.NetworkInterfaces) != 1 {
				t.Fatalf("network interfaces = %d, want 1", len(vm.NetworkInterfaces))
			}
			nic := vm.NetworkInterfaces[0]
			if nic.GetNetwork() != tc.network || nic.GetSubnetwork() != tc.subnetwork {
				t.Errorf("network/subnetwork = %q/%q, want %q/%q", nic.GetNetwork(), nic.GetSubnetwork(), tc.network, tc.subnetwork)
			}
			if tc.network == "" && nic.Network != nil {
				t.Error("unset network must remain omitted from the API request")
			}
			if tc.subnetwork == "" && nic.Subnetwork != nil {
				t.Error("unset subnetwork must remain omitted from the API request")
			}
			if len(nic.AccessConfigs) != 1 || nic.AccessConfigs[0].GetType() != "ONE_TO_ONE_NAT" {
				t.Error("runner must retain its external IP for GitHub access")
			}
		})
	}
}
