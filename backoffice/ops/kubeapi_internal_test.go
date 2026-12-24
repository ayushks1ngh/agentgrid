package ops

import "testing"

// A rollout is complete only when the controller has seen the newest template and
// every replica is updated, present, available and none is unavailable.
func TestACompleteRolloutIsKubernetesOwnDefinition(t *testing.T) {
	mk := func(gen, seen int64, want, replicas, updated, avail, unavail int32) deployment {
		var d deployment
		d.Metadata.Generation = gen
		d.Spec.Replicas = &want
		d.Status.ObservedGeneration, d.Status.Replicas, d.Status.UpdatedReplicas = seen, replicas, updated
		d.Status.AvailableReplicas, d.Status.UnavailableReplicas = avail, unavail
		return d
	}
	for name, c := range map[string]struct {
		d    deployment
		want bool
	}{
		"complete":                   {mk(5, 5, 2, 2, 2, 2, 0), true},
		"controller has not seen it": {mk(5, 4, 2, 2, 2, 2, 0), false},
		"an old pod is still there":  {mk(5, 5, 2, 3, 2, 2, 0), false},
		"not all updated":            {mk(5, 5, 2, 2, 1, 2, 0), false},
		"not all available":          {mk(5, 5, 2, 2, 2, 1, 0), false},
		"something unavailable":      {mk(5, 5, 2, 2, 2, 2, 1), false},
		"scaled to zero is complete": {mk(5, 5, 0, 0, 0, 0, 0), true},
	} {
		if got := c.d.complete(); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
	var unset deployment // spec.replicas absent means one
	unset.Metadata.Generation, unset.Status.ObservedGeneration = 2, 2
	unset.Status.Replicas, unset.Status.UpdatedReplicas, unset.Status.AvailableReplicas = 1, 1, 1
	if !unset.complete() {
		t.Error("a deployment with no replicas set is one replica")
	}
}
