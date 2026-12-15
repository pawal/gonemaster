package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"codeberg.org/pawal/gonemaster/cmd/internal/clitest"
	"codeberg.org/pawal/gonemaster/cmd/internal/enginetest"
	"codeberg.org/pawal/gonemaster/engine"
)

func TestRunHelp(t *testing.T) {
	res := clitest.Run(t, run, "--help")
	res.RequireCode(t, 0)

	help := res.Err
	for _, fragment := range []string{
		"Usage:",
		"-H, --hostname",
		"-w, --warning",
		"-c, --critical",
		"-t, --timeout",
		"--force-ipv6",
		"--source-addr4",
		"--sourceaddr4",
		"--exclude",
	} {
		if !strings.Contains(help, fragment) {
			t.Fatalf("expected %q in usage output", fragment)
		}
	}
}

func TestRunVersion(t *testing.T) {
	res := clitest.Run(t, run, "--version")
	res.RequireCode(t, 0)
	res.RequireOutContains(t, "Gonemaster version")
	res.RequireOutContains(t, "Miekg DNS version")
}

func TestRunMissingDomain(t *testing.T) {
	res := clitest.Run(t, run)
	res.RequireCode(t, 3)
	res.RequireErrContains(t, "Usage:")
}

func TestExpandVerboseArgs(t *testing.T) {
	args := expandVerboseArgs([]string{"-vvv", "--domain", "example.com"})
	if len(args) != 5 {
		t.Fatalf("expected 5 args, got %d", len(args))
	}
	if args[0] != "-v" || args[1] != "-v" || args[2] != "-v" {
		t.Fatalf("expected expanded -v flags, got %v", args[:3])
	}
}

func TestMaxLevel(t *testing.T) {
	entries := []engine.LogEntry{
		{Level: "NOTICE"},
		{Level: "WARNING"},
	}
	level := maxLevel(entries)
	if level != "WARNING" {
		t.Fatalf("expected WARNING, got %s", level)
	}
}

// ANSI, NUL and CR would allow terminal hijack in nagios web UIs, and a raw
// pipe would corrupt Nagios perfdata parsing.
func TestRunVerboseSanitizesAttackerControlChars(t *testing.T) {
	enginetest.Stub(t, &runEngine, func(_ engine.RunRequest) ([]engine.LogEntry, error) {
		return []engine.LogEntry{{
			Module:    "NAMESERVER",
			Testcase:  "NS01",
			Tag:       "UNREGISTERED_ATTACK_TAG",
			Level:     "WARNING",
			Timestamp: 1.0,
			Args: map[string]any{
				"version_string": "\x1b[34mblue\x1b[0m",
				"trailing":       "ok\r\nfake|perf=999",
				"nul":            "x\x00y",
			},
		}}, nil
	})

	res := clitest.Run(t, run, "-H", "example.com", "-v")
	res.RequireCode(t, 1)

	body := []byte(res.Out)
	if !bytes.HasPrefix(body, []byte("ZONE WARNING")) {
		t.Fatalf("expected ZONE WARNING status line, got %q", body)
	}

	// Newlines separate the status line from the verbose entries.
	clitest.RequireNoControlBytes(t, body, '\n')
	for _, want := range []string{
		`\027[34mblue\027[0m`,
		`\013`, // CR
		`\000`, // NUL
	} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("expected %q in nagios verbose output, got %q", want, body)
		}
	}

	// With the injected \n escaped, the pipe-separator attack cannot start a
	// new line: 1 newline for the status, 1 for the single verbose entry.
	if n := bytes.Count(body, []byte{'\n'}); n != 2 {
		t.Fatalf("expected 2 newlines (status + 1 entry), got %d in %q", n, body)
	}
}

// An engine panic is UNKNOWN on one status line, with the stack on stderr.
func TestRunEnginePanicIsUnknown(t *testing.T) {
	enginetest.Stub(t, &runEngine, func(engine.RunRequest) ([]engine.LogEntry, error) {
		return nil, &engine.PanicError{Value: "boom\nfake", Stack: []byte("goroutine 7 [running]:\n")}
	})

	res := clitest.Run(t, run, "-H", "example.com")
	res.RequireCode(t, 3)
	if want := "ZONE UNKNOWN - panic: boom\\x0afake\n"; res.Out != want {
		t.Fatalf("stdout = %q, want %q", res.Out, want)
	}
	res.RequireErrContains(t, "goroutine 7 [running]:")
}

// A result with a testcase or module error is UNKNOWN, naming what did not complete.
func TestRunIncompleteResultIsUnknown(t *testing.T) {
	tests := []struct {
		name  string
		entry engine.LogEntry
		want  string
	}{
		{"testcase", engine.LogEntry{Module: "System", Tag: "TESTCASE_ERROR", Level: "ERROR", Args: map[string]any{"testcase": "Basic02", "exception": "panic: boom"}}, "ZONE UNKNOWN - Basic02 did not complete: panic: boom\n"},
		{"module", engine.LogEntry{Module: "System", Tag: "MODULE_ERROR", Level: "ERROR", Args: map[string]any{"module": "Zone", "exception": "bad\nline"}}, "ZONE UNKNOWN - Zone did not complete: bad\\x0aline\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			enginetest.Entries(t, &runEngine, tt.entry)
			res := clitest.Run(t, run, "-H", "example.com")
			res.RequireCode(t, 3)
			if res.Out != tt.want {
				t.Fatalf("stdout = %q, want %q", res.Out, tt.want)
			}
		})
	}
}

// TestRunVerbosePreservesSafeMessages is the negative case: benign
// Unicode in a verbose entry must reach stdout unchanged.
func TestRunVerbosePreservesSafeMessages(t *testing.T) {
	enginetest.Stub(t, &runEngine, func(_ engine.RunRequest) ([]engine.LogEntry, error) {
		return []engine.LogEntry{{
			Module:    "NAMESERVER",
			Testcase:  "NS01",
			Tag:       "UNREGISTERED_BENIGN_TAG",
			Level:     "WARNING",
			Timestamp: 1.0,
			Args:      map[string]any{"label": "café résumé"},
		}}, nil
	})

	res := clitest.Run(t, run, "-H", "example.com", "-v")
	res.RequireCode(t, 1)
	res.RequireOutContains(t, "café résumé")
	if strings.Contains(res.Out, `\x`) {
		t.Fatalf("benign verbose output produced escapes: %q", res.Out)
	}
}

func TestStatusForLevelHonorsCustomThresholds(t *testing.T) {
	thresholds, err := parseSeverityThresholds("NOTICE", "CRITICAL")
	if err != nil {
		t.Fatalf("unexpected threshold error: %v", err)
	}

	status := statusForLevel("ERROR", thresholds)
	if status.code != 1 || status.text != "WARNING" {
		t.Fatalf("expected ERROR to map to WARNING, got %#v", status)
	}
}

// rejectCase is one CLI invocation the flag validation must reject with the
// Nagios UNKNOWN exit code.
type rejectCase struct {
	name string
	args []string
	want string
}

func runRejectCases(t *testing.T, cases []rejectCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			enginetest.Capture(t, &runEngine, nil)

			clitest.Run(t, run, tc.args...).
				RequireCode(t, 3).
				RequireErrContains(t, tc.want).
				RequireOutEmpty(t)
		})
	}
}

func TestRunRejectsInvalidFlags(t *testing.T) {
	runRejectCases(t, []rejectCase{
		{"invalid domain", []string{"-H", "bad!label.com"}, "with a character not permitted"},
		{"invalid source-addr4", []string{"--domain", "example.com", "--source-addr4", "not-an-ip"}, "--source-addr4 must be a valid IPv4 address"},
		{"invalid source-addr6", []string{"--domain", "example.com", "--source-addr6", "192.0.2.5"}, "--source-addr6 must be a valid IPv6 address"},
		{"unknown warning level", []string{"--domain", "example.com", "--warning", "bogus"}, "--warning must be one of"},
		{"warning not lower than critical", []string{"--domain", "example.com", "--warning", "ERROR", "--critical", "WARNING"}, "--warning must be lower severity than --critical"},
		{"zero timeout", []string{"--domain", "example.com", "--timeout", "0"}, "--timeout must be >= 1"},
		{"negative rrsig-warn-days", []string{"-H", "example.com", "--rrsig-warn-days", "-1"}, "--rrsig-warn-days"},
		{"ds without ns", []string{"-H", "example.com", "--ds", "12345,13,2,ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789"}, "--ds requires --ns"},
		{"malformed ns", []string{"-H", "example.com", "--ns", "ns1/bad/extra"}, "undelegated nameserver"},
		{"malformed ds", []string{"-H", "example.com", "--ns", "ns1.example.com", "--ds", "notvalid"}, "undelegated DS"},
		{"invalid grade-warning", []string{"-H", "example.com", "--grade-warning", "Z"}, "--grade-warning"},
		{"invalid grade-critical", []string{"-H", "example.com", "--grade-critical", "X"}, "--grade-critical"},
		{"grade-warning not better than grade-critical", []string{"-H", "example.com", "--grade-warning", "F", "--grade-critical", "C"}, "--grade-warning must be a better grade"},
	})
}

func TestRunRejectsBadExclude(t *testing.T) {
	runRejectCases(t, []rejectCase{
		{"unknown name", []string{"-H", "example.com", "--exclude", "basic01,nope99"}, `unknown excluded testcase or module "nope99"`},
		{"excluded testcase", []string{"-H", "example.com", "--testcase", "dnssec04", "--exclude", "dnssec"}, `testcase "dnssec04" is excluded`},
		{"excluded module", []string{"-H", "example.com", "--module", "dnssec", "--exclude", "dnssec"}, `module "dnssec" is excluded`},
	})
}

func TestRunPassesExclude(t *testing.T) {
	var captured engine.RunRequest
	enginetest.Capture(t, &runEngine, &captured)

	clitest.Run(t, run, "-H", "example.com", "--exclude", "dnssec10", "--exclude", "zone01,Basic03").RequireCode(t, 0)
	if want := []string{"dnssec10", "zone01,Basic03"}; !slices.Equal(captured.Exclude, want) {
		t.Fatalf("Exclude = %v, want %v", captured.Exclude, want)
	}
}

func TestRunNormalizesTheDomain(t *testing.T) {
	tests := []struct{ input, want string }{
		{"192.0.2.1", "1.2.0.192.in-addr.arpa"},
		{"2001:db8::1", "1.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.0.8.b.d.0.1.0.0.2.ip6.arpa"},
		{"räksmörgås.se", "xn--rksmrgs-5wao1o.se"},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			var captured engine.RunRequest
			enginetest.Capture(t, &runEngine, &captured)

			clitest.Run(t, run, "-H", tc.input).RequireCode(t, 0)
			if captured.Domain != tc.want {
				t.Fatalf("Domain = %q, want %q", captured.Domain, tc.want)
			}
		})
	}
}

func TestRRSIGWarnDaysHint(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantHint bool
	}{
		{"excluded dnssec04", []string{"-H", "example.com", "--exclude", "DNSSEC04", "--rrsig-warn-days", "14"}, true},
		{"full run", []string{"-H", "example.com", "--exclude", "dnssec10", "--rrsig-warn-days", "14"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enginetest.Capture(t, &runEngine, nil)

			res := clitest.Run(t, run, tc.args...)
			res.RequireCode(t, 0)
			if tc.wantHint {
				res.RequireErrContains(t, "--rrsig-warn-days only affects dnssec04, which --exclude removes")
			} else if strings.Contains(res.Err, "--rrsig-warn-days only affects") {
				t.Fatalf("unexpected hint: %q", res.Err)
			}
		})
	}
}

func TestRunParsesPreferredAliases(t *testing.T) {
	var captured engine.RunRequest
	enginetest.Capture(t, &runEngine, &captured)

	res := clitest.Run(t, run, "-H", "example.com", "--source-addr4", "192.0.2.50", "--source-addr6", "2001:db8::50", "--force-ipv6")
	res.RequireCode(t, 0)
	if captured.Domain != "example.com" {
		t.Fatalf("unexpected domain: %q", captured.Domain)
	}
	if captured.SourceAddr4 == nil || *captured.SourceAddr4 != "192.0.2.50" {
		t.Fatalf("unexpected SourceAddr4 override: %#v", captured.SourceAddr4)
	}
	if captured.SourceAddr6 == nil || *captured.SourceAddr6 != "2001:db8::50" {
		t.Fatalf("unexpected SourceAddr6 override: %#v", captured.SourceAddr6)
	}
	if captured.IPv6 == nil || !*captured.IPv6 {
		t.Fatalf("expected IPv6 override to be enabled, got %#v", captured.IPv6)
	}
}

func TestRunParsesLegacySourceAddrAliases(t *testing.T) {
	var captured engine.RunRequest
	enginetest.Capture(t, &runEngine, &captured)

	res := clitest.Run(t, run, "--domain", "example.com", "--sourceaddr4", "192.0.2.50", "--sourceaddr6", "2001:db8::50")
	res.RequireCode(t, 0)
	if captured.SourceAddr4 == nil || *captured.SourceAddr4 != "192.0.2.50" {
		t.Fatalf("unexpected SourceAddr4 override: %#v", captured.SourceAddr4)
	}
	if captured.SourceAddr6 == nil || *captured.SourceAddr6 != "2001:db8::50" {
		t.Fatalf("unexpected SourceAddr6 override: %#v", captured.SourceAddr6)
	}
}

func TestRunAppliesCustomThresholds(t *testing.T) {
	enginetest.Stub(t, &runEngine, func(req engine.RunRequest) ([]engine.LogEntry, error) {
		return []engine.LogEntry{{Level: "ERROR"}}, nil
	})

	res := clitest.Run(t, run, "--domain", "example.com", "--warning", "WARNING", "--critical", "CRITICAL")
	res.RequireCode(t, 1)
	res.RequireOutContains(t, "ZONE WARNING")
}

func TestRunTimeoutReturnsUnknown(t *testing.T) {
	enginetest.Stub(t, &runEngine, func(req engine.RunRequest) ([]engine.LogEntry, error) {
		deadline, ok := req.Context.Deadline()
		if !ok {
			t.Fatalf("expected timeout context deadline")
		}
		if time.Until(deadline) <= 0 {
			t.Fatalf("expected a future deadline, got %v", deadline)
		}
		return nil, context.DeadlineExceeded
	})

	clitest.Run(t, run, "-H", "example.com", "-t", "1").
		RequireCode(t, 3).
		RequireOutContains(t, "ZONE UNKNOWN - plugin timed out after 1s")
}

func TestUndelegatedNSPassedToEngine(t *testing.T) {
	var captured engine.RunRequest
	enginetest.Capture(t, &runEngine, &captured)

	res := clitest.Run(t, run, "-H", "example.com", "--ns", "ns1.example.com/192.0.2.1", "--ns", "ns2.example.com")
	res.RequireCode(t, 0)
	if len(captured.UndelegatedNameservers) != 2 {
		t.Fatalf("expected 2 undelegated nameservers, got %d", len(captured.UndelegatedNameservers))
	}
	if captured.UndelegatedNameservers[0].Name != "ns1.example.com" {
		t.Fatalf("expected ns1.example.com, got %q", captured.UndelegatedNameservers[0].Name)
	}
	if captured.UndelegatedNameservers[0].IP != "192.0.2.1" {
		t.Fatalf("expected 192.0.2.1, got %q", captured.UndelegatedNameservers[0].IP)
	}
	if captured.UndelegatedNameservers[1].Name != "ns2.example.com" {
		t.Fatalf("expected ns2.example.com, got %q", captured.UndelegatedNameservers[1].Name)
	}
	if captured.UndelegatedNameservers[1].IP != "" {
		t.Fatalf("expected empty IP, got %q", captured.UndelegatedNameservers[1].IP)
	}
}

func TestUndelegatedDSPassedToEngine(t *testing.T) {
	var captured engine.RunRequest
	enginetest.Capture(t, &runEngine, &captured)

	res := clitest.Run(t, run, "-H", "example.com", "--ns", "ns1.example.com/192.0.2.1", "--ds", "12345,13,2,ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789")
	res.RequireCode(t, 0)
	if len(captured.UndelegatedDSInfo) != 1 {
		t.Fatalf("expected 1 DS record, got %d", len(captured.UndelegatedDSInfo))
	}
	ds := captured.UndelegatedDSInfo[0]
	if ds.KeyTag != 12345 || ds.Algorithm != 13 || ds.DigestType != 2 {
		t.Fatalf("DS fields wrong: %+v", ds)
	}
}

func TestHelpIncludesNSAndDS(t *testing.T) {
	res := clitest.Run(t, run, "--help")
	res.RequireCode(t, 0)
	help := res.Err
	for _, fragment := range []string{"--ns", "--ds"} {
		if !strings.Contains(help, fragment) {
			t.Fatalf("expected %q in usage output", fragment)
		}
	}
}

func TestRRSIGWarnDaysSetsProfileOnRequest(t *testing.T) {
	var profileContent []byte
	enginetest.Stub(t, &runEngine, func(req engine.RunRequest) ([]engine.LogEntry, error) {
		if req.Profile != "" {
			// Read profile while temp file still exists (before run() defers cleanup).
			profileContent, _ = os.ReadFile(req.Profile)
		}
		return nil, nil
	})

	res := clitest.Run(t, run, "-H", "example.com", "--testcase", "dnssec04", "--rrsig-warn-days", "14")
	res.RequireCode(t, 0)
	if len(profileContent) == 0 {
		t.Fatal("expected profile content to be captured inside engine stub")
	}
	var p map[string]any
	if err := json.Unmarshal(profileContent, &p); err != nil {
		t.Fatalf("parse profile: %v", err)
	}
	vars, _ := p["test_cases_vars"].(map[string]any)
	dnssec04, _ := vars["dnssec04"].(map[string]any)
	remaining, _ := dnssec04["REMAINING_SHORT"].(float64)
	if int(remaining) != 14*86400 {
		t.Fatalf("expected REMAINING_SHORT=%d, got %d", 14*86400, int(remaining))
	}
}

func TestRRSIGWarnDaysZeroLeavesProfileUnchanged(t *testing.T) {
	var captured engine.RunRequest
	enginetest.Capture(t, &runEngine, &captured)

	res := clitest.Run(t, run, "-H", "example.com")
	res.RequireCode(t, 0)
	if captured.Profile != "" {
		t.Fatalf("expected Profile to be empty, got %q", captured.Profile)
	}
}

func TestBuildMergedProfileNoOverride(t *testing.T) {
	path, cleanup, err := buildMergedProfile("", 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cleanup != nil {
		t.Fatal("expected no cleanup for zero rrsigWarnDays")
	}
	if path != "" {
		t.Fatalf("expected empty path, got %q", path)
	}
}

func TestBuildMergedProfileWritesTempFile(t *testing.T) {
	path, cleanup, err := buildMergedProfile("", 7)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cleanup == nil {
		t.Fatal("expected cleanup function")
	}
	defer cleanup()

	if path == "" {
		t.Fatal("expected non-empty temp file path")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read temp file: %v", err)
	}
	var p map[string]any
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatalf("parse temp file: %v", err)
	}
	vars, _ := p["test_cases_vars"].(map[string]any)
	dnssec04, _ := vars["dnssec04"].(map[string]any)
	remaining, _ := dnssec04["REMAINING_SHORT"].(float64)
	if int(remaining) != 7*86400 {
		t.Fatalf("expected REMAINING_SHORT=%d, got %d", 7*86400, int(remaining))
	}
}

func TestHelpIncludesRRSIGWarnDays(t *testing.T) {
	res := clitest.Run(t, run, "--help")
	res.RequireCode(t, 0)
	res.RequireErrContains(t, "--rrsig-warn-days")
}

// --- Grade-based threshold tests -------------------------------------------

func TestParseGradeThresholds(t *testing.T) {
	for _, tc := range []struct {
		name         string
		warning      string
		critical     string
		wantErr      string
		wantActive   bool
		wantWarning  string
		wantCritical string
	}{
		{name: "both grades", warning: "C", critical: "F", wantActive: true, wantWarning: "C", wantCritical: "F"},
		{name: "neither grade"},
		{name: "only warning", warning: "B", wantActive: true, wantWarning: "B"},
		{name: "unknown warning grade", warning: "Z", critical: "F", wantErr: "--grade-warning"},
		{name: "unknown critical grade", warning: "C", critical: "X", wantErr: "--grade-critical"},
		{name: "warning worse than critical", warning: "F", critical: "C", wantErr: "--grade-warning must be a better grade"},
		{name: "warning equals critical", warning: "C", critical: "C", wantErr: "--grade-warning must be a better grade"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gt, err := parseGradeThresholds(tc.warning, tc.critical)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gt.isActive() != tc.wantActive {
				t.Fatalf("isActive = %v, want %v", gt.isActive(), tc.wantActive)
			}
			if gt.warningGrade != tc.wantWarning || gt.criticalGrade != tc.wantCritical {
				t.Fatalf("grades: warning=%q critical=%q, want warning=%q critical=%q", gt.warningGrade, gt.criticalGrade, tc.wantWarning, tc.wantCritical)
			}
		})
	}
}

func TestStatusForGrade(t *testing.T) {
	for _, tc := range []struct {
		name     string
		warning  string
		critical string
		grade    string
		wantCode int
		wantText string
	}{
		{"better than warning", "C", "F", "A", 0, "OK"},
		{"at warning threshold", "C", "F", "C", 1, "WARNING"},
		{"between the thresholds", "C", "F", "D", 1, "WARNING"},
		{"at critical threshold", "C", "F", "F", 2, "CRITICAL"},
		{"warning only, at threshold", "B", "", "B", 1, "WARNING"},
		{"warning only, better", "B", "", "A", 0, "OK"},
		{"warning only, worst grade stays warning", "B", "", "F", 1, "WARNING"},
		{"critical only, at threshold", "", "F", "F", 2, "CRITICAL"},
		{"critical only, no warning threshold to trip", "", "F", "D", 0, "OK"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gt, err := parseGradeThresholds(tc.warning, tc.critical)
			if err != nil {
				t.Fatalf("parse thresholds: %v", err)
			}
			if s := statusForGrade(tc.grade, gt); s.code != tc.wantCode || s.text != tc.wantText {
				t.Fatalf("statusForGrade(%q) = %+v, want code %d text %q", tc.grade, s, tc.wantCode, tc.wantText)
			}
		})
	}
}

func TestWorstStatus(t *testing.T) {
	ok := nagiosStatus{text: "OK", code: 0}
	warn := nagiosStatus{text: "WARNING", code: 1}
	crit := nagiosStatus{text: "CRITICAL", code: 2}

	if worstStatus(ok, warn) != warn {
		t.Fatal("expected WARNING > OK")
	}
	if worstStatus(crit, warn) != crit {
		t.Fatal("expected CRITICAL > WARNING")
	}
	if worstStatus(ok, ok) != ok {
		t.Fatal("expected OK when both OK")
	}
}

func TestGradeModeExitCodeOK(t *testing.T) {
	// Empty entries → score 100, grade A → OK with --grade-warning C --grade-critical F
	enginetest.Stub(t, &runEngine, func(_ engine.RunRequest) ([]engine.LogEntry, error) {
		return []engine.LogEntry{}, nil
	})

	res := clitest.Run(t, run, "-H", "example.com", "--grade-warning", "C", "--grade-critical", "F")
	res.RequireCode(t, 0)
	res.RequireOutContains(t, "ZONE OK")
}

func TestGradeModeExitCodeCritical(t *testing.T) {
	// CRITICAL entry → score forced to 10, grade F → CRITICAL with --grade-critical F
	enginetest.Stub(t, &runEngine, func(_ engine.RunRequest) ([]engine.LogEntry, error) {
		return []engine.LogEntry{
			{Module: "BASIC", Tag: "NO_NS", Level: "CRITICAL"},
		}, nil
	})

	res := clitest.Run(t, run, "-H", "example.com", "--grade-warning", "C", "--grade-critical", "F")
	res.RequireCode(t, 2)
	res.RequireOutContains(t, "ZONE CRITICAL")
}

func TestGradeModeOutputIncludesGradeAndScore(t *testing.T) {
	enginetest.Stub(t, &runEngine, func(_ engine.RunRequest) ([]engine.LogEntry, error) {
		return []engine.LogEntry{}, nil
	})

	res := clitest.Run(t, run, "-H", "example.com", "--grade-warning", "C", "--grade-critical", "F")

	output := res.Out
	if !strings.Contains(output, "grade") {
		t.Fatalf("expected 'grade' in output, got %q", output)
	}
	if !strings.Contains(output, "score") {
		t.Fatalf("expected 'score' in output, got %q", output)
	}
}

func TestGradeModeWorstOfSeverityAndGrade(t *testing.T) {
	// Severity check: ERROR → WARNING (--warning ERROR --critical CRITICAL)
	// Grade check: grade A → OK (--grade-warning C --grade-critical F)
	// Result should be WARNING (severity wins)
	enginetest.Stub(t, &runEngine, func(_ engine.RunRequest) ([]engine.LogEntry, error) {
		return []engine.LogEntry{
			{Module: "NAMESERVER", Tag: "NS_NO_RESPONSE", Level: "ERROR"},
		}, nil
	})

	res := clitest.Run(t, run, "-H", "example.com", "--warning", "WARNING", "--critical", "CRITICAL", "--grade-warning", "C", "--grade-critical", "F")
	res.RequireCode(t, 1)
}

func TestHelpIncludesGradeFlags(t *testing.T) {
	res := clitest.Run(t, run, "--help")
	res.RequireCode(t, 0)
	help := res.Err
	for _, fragment := range []string{"--grade-warning", "--grade-critical"} {
		if !strings.Contains(help, fragment) {
			t.Fatalf("expected %q in usage output", fragment)
		}
	}
}

func TestRunAllowNonGlobalFlag(t *testing.T) {
	// --allow-non-global sets the RunRequest override that disables the guard.
	var captured engine.RunRequest
	enginetest.Capture(t, &runEngine, &captured)
	res := clitest.Run(t, run, "-H", "example.com", "--allow-non-global")
	res.RequireCode(t, 0)
	if captured.AllowNonGlobalTargets == nil || !*captured.AllowNonGlobalTargets {
		t.Fatalf("expected AllowNonGlobalTargets true, got %#v", captured.AllowNonGlobalTargets)
	}
}
