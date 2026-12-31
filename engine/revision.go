package engine

// OutputRevision is raised by a change that can alter the entries a run produces for some zone.
const OutputRevision = 3

// ChangedTestcases maps each raise of OutputRevision to the testcases it changed, "all" for a DNS library bump.
var ChangedTestcases = map[int][]string{
	2: {
		"nameserver02",
		"dnssec02", "dnssec05", "dnssec08", "dnssec09", "dnssec10", "dnssec14", "dnssec15", "dnssec16",
		"dnssec17", "dnssec18", "dnssec19", "dnssec21", "dnssec22", "dnssec23", "dnssec24",
	},
	3: {"dnssec01", "dnssec10", "zone11"},
}
