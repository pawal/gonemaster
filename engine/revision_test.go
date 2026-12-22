package engine

import "testing"

func TestChangedTestcasesMatchOutputRevision(t *testing.T) {
	for rev := 2; rev <= OutputRevision; rev++ {
		if len(ChangedTestcases[rev]) == 0 {
			t.Errorf("revision %d: no changed testcases", rev)
		}
	}
	for rev, testcases := range ChangedTestcases {
		if rev < 2 || rev > OutputRevision {
			t.Errorf("revision %d: outside 2..%d", rev, OutputRevision)
		}
		for _, tc := range testcases {
			if tc != "all" && testcaseModule(tc) == "" {
				t.Errorf("revision %d: unknown testcase %q", rev, tc)
			}
		}
	}
}
