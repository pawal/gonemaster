package dnssecchain

import "testing"

func TestSummaryEvidence(t *testing.T) {
	parent := Parent{ServersQueried: []string{"192.0.2.1"}}
	child := Child{ServersQueried: []string{"203.0.113.1"}}
	for _, tc := range []struct {
		name    string
		summary *Summary
		want    int
	}{
		{"nil", nil, -1},
		{"no servers", &Summary{}, 0},
		{"child only", &Summary{Child: child}, 1},
		{"parent only", &Summary{Parent: parent}, 2},
		{"undelegated DS input", &Summary{Parent: Parent{DSSource: DSSourceInput}}, 2},
		{"parent and child", &Summary{Parent: parent, Child: child}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.summary.Evidence(); got != tc.want {
				t.Fatalf("Evidence() = %d, want %d", got, tc.want)
			}
		})
	}
}
