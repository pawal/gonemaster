package engine

// OutputRevision is raised by a change that can alter the entries a run produces for some zone.
const OutputRevision = 2

// ChangedTestcases maps each raise of OutputRevision to the testcases it changed, "all" for a DNS library bump.
var ChangedTestcases = map[int][]string{
	2: {"nameserver02"},
}
