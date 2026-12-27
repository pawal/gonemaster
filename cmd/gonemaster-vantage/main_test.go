package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"codeberg.org/pawal/gonemaster/cmd/internal/clitest"
	"codeberg.org/pawal/gonemaster/cmd/internal/enginetest"
	"codeberg.org/pawal/gonemaster/engine"
	"codeberg.org/pawal/gonemaster/vantage"
)

// The unknown profile property gives one log line at WARN.
const testPayload = `{
	"protocol": 1, "assignment": "p4Vn8TzH3cWe", "domain": "example.com",
	"stored_level": "INFO", "timeout_seconds": 60,
	"profile": {"net": {"allow_non_global_targets": true, "future": 1}}
}`

// stubHost gives the host a source address per network and clears the environment of the command.
func stubHost(t *testing.T, sources map[string]string) {
	t.Helper()
	for _, env := range envNames {
		t.Setenv(env, "")
	}
	previous := detectSource
	detectSource = func(network, source string) (string, error) {
		if source != "" {
			return source, nil
		}
		return sources[network], nil
	}
	t.Cleanup(func() { detectSource = previous })
}

func stubBothFamilies(t *testing.T) {
	t.Helper()
	stubHost(t, map[string]string{"udp4": "198.51.100.7", "udp6": "2001:db8:7::7"})
}

// runWith runs the command with stdin as its standard input.
func runWith(t *testing.T, stdin string, args ...string) clitest.Result {
	t.Helper()
	return clitest.Run(t, func(args []string, out, errOut io.Writer) int {
		return run(args, strings.NewReader(stdin), out, errOut)
	}, args...)
}

// requireNoRun fails the test when the engine is called.
func requireNoRun(t *testing.T) {
	t.Helper()
	enginetest.Stub(t, &runEngine, func(engine.RunRequest) ([]engine.LogEntry, error) {
		t.Error("the engine ran")
		return nil, nil
	})
}

// decodeReport requires one report and nothing else on standard output.
func decodeReport(t *testing.T, res clitest.Result) vantage.Report {
	t.Helper()
	var report vantage.Report
	if err := json.Unmarshal([]byte(res.Out), &report); err != nil {
		t.Fatalf("stdout = %q: %v", res.Out, err)
	}
	if !strings.HasSuffix(res.Out, "}\n") {
		t.Fatalf("stdout = %q, want a newline after the report", res.Out)
	}
	return report
}

func TestRunWritesReport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "payload.json")
	if err := os.WriteFile(path, []byte(testPayload), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, payload, stdin string
	}{
		{name: "file", payload: path},
		{name: "standard input", payload: "-", stdin: testPayload},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stubBothFamilies(t)
			var req engine.RunRequest
			enginetest.Stub(t, &runEngine, func(r engine.RunRequest) ([]engine.LogEntry, error) {
				req = r
				return []engine.LogEntry{{Tag: "B01_CHILD_FOUND"}}, nil
			})
			res := runWith(t, tt.stdin, "run", "--payload", tt.payload).RequireCode(t, 0).RequireErrContains(t, "level=WARN", "net.future")
			report := decodeReport(t, res)
			if report.Assignment != "p4Vn8TzH3cWe" || report.Status != vantage.StatusDone {
				t.Errorf("report = %s, %s, want p4Vn8TzH3cWe, done", report.Assignment, report.Status)
			}
			if len(report.Entries) != 1 || report.Entries[0].Tag != "B01_CHILD_FOUND" {
				t.Errorf("entries = %v, want one B01_CHILD_FOUND", report.Entries)
			}
			if want := (vantage.Sources{IPv4: "198.51.100.7", IPv6: "2001:db8:7::7"}); report.Sources != want {
				t.Errorf("sources = %v, want %v", report.Sources, want)
			}
			if got := *req.BadkeysPath; got != "/usr/share/gonemaster/badkeys" {
				t.Errorf("badkeys path = %q, want /usr/share/gonemaster/badkeys", got)
			}
		})
	}
}

func TestRunFailedReport(t *testing.T) {
	for _, tt := range []struct {
		err  error
		code string
	}{
		{err: errors.New("refused"), code: "engine_error"},
		{err: &engine.PanicError{Value: "index out of range"}, code: "engine_panic"},
	} {
		t.Run(tt.code, func(t *testing.T) {
			stubBothFamilies(t)
			enginetest.Stub(t, &runEngine, func(engine.RunRequest) ([]engine.LogEntry, error) { return nil, tt.err })
			report := decodeReport(t, runWith(t, testPayload, "run", "--payload", "-").RequireCode(t, 0))
			if report.Status != vantage.StatusFailed || report.Error == nil || report.Error.Code != tt.code {
				t.Errorf("status = %s, error = %v, want failed, %s", report.Status, report.Error, tt.code)
			}
		})
	}
}

func TestRunTimeout(t *testing.T) {
	stubBothFamilies(t)
	enginetest.Stub(t, &runEngine, func(req engine.RunRequest) ([]engine.LogEntry, error) {
		<-req.Context.Done()
		return []engine.LogEntry{{Tag: "PARTIAL"}}, nil
	})
	synctest.Test(t, func(t *testing.T) {
		runWith(t, testPayload, "run", "--payload", "-").RequireCode(t, 1).RequireOutEmpty(t).RequireErrContains(t, "deadline exceeded")
	})
}

func TestRunRefused(t *testing.T) {
	for _, tt := range []struct {
		name    string
		args    []string
		stdin   string
		wantErr string
	}{
		{name: "no subcommand", wantErr: "Usage: gonemaster-vantage run"},
		{name: "unknown subcommand", args: []string{"poll"}, wantErr: `unknown subcommand "poll"`},
		{name: "no payload option", args: []string{"run"}, wantErr: "--payload is required"},
		{name: "extra argument", args: []string{"run", "--payload", "-", "more"}, stdin: testPayload, wantErr: `unexpected argument "more"`},
		{name: "unknown option", args: []string{"run", "--central", "x"}, wantErr: "-central"},
		{name: "log format", args: []string{"run", "--payload", "-", "--log-format", "xml"}, stdin: testPayload, wantErr: `--log-format "xml"`},
		{name: "log level", args: []string{"run", "--payload", "-", "--log-level", "loud"}, stdin: testPayload, wantErr: "-log-level"},
		{name: "empty badkeys path", args: []string{"run", "--payload", "-", "--badkeys-path", ""}, stdin: testPayload, wantErr: "--badkeys-path must not be empty"},
		{name: "missing file", args: []string{"run", "--payload", "missing.json"}, wantErr: "missing.json"},
		{name: "not a payload", args: []string{"run", "--payload", "-"}, stdin: "{", wantErr: "unexpected end of JSON input"},
		{name: "protocol", args: []string{"run", "--payload", "-"}, stdin: `{"protocol": 2}`, wantErr: "protocol 2 is not supported"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stubBothFamilies(t)
			requireNoRun(t)
			runWith(t, tt.stdin, tt.args...).RequireCode(t, 1).RequireOutEmpty(t).RequireErrContains(t, tt.wantErr)
		})
	}
}

func TestRunNoUsableFamily(t *testing.T) {
	for _, tt := range []struct {
		name    string
		sources map[string]string
		args    []string
	}{
		{name: "host has neither"},
		{name: "both disabled", sources: map[string]string{"udp4": "198.51.100.7", "udp6": "2001:db8:7::7"}, args: []string{"--no-ipv4", "--no-ipv6"}},
		{name: "only IPv4, disabled", sources: map[string]string{"udp4": "198.51.100.7"}, args: []string{"--no-ipv4"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stubHost(t, tt.sources)
			requireNoRun(t)
			args := append([]string{"run", "--payload", "-"}, tt.args...)
			runWith(t, testPayload, args...).RequireCode(t, 1).RequireOutEmpty(t).RequireErrContains(t, "neither IPv4 nor IPv6 is usable")
		})
	}
}

func TestRunSourceAddress(t *testing.T) {
	// The real detection: no address is on the host and nothing is sent.
	for _, tt := range []struct {
		name    string
		args    []string
		wantErr []string
	}{
		{name: "not on the host", args: []string{"--no-ipv6", "--sourceaddr4", "192.0.2.1"}, wantErr: []string{"level=WARN", "address=192.0.2.1", "neither IPv4 nor IPv6"}},
		{name: "wrong family", args: []string{"--sourceaddr4", "2001:db8::1"}, wantErr: []string{"not usable on udp4"}},
		{name: "IPv4 disabled", args: []string{"--no-ipv4", "--sourceaddr4", "eth0"}, wantErr: []string{"source address: ParseAddr"}},
		{name: "IPv6 disabled", args: []string{"--no-ipv6", "--sourceaddr6", "eth0"}, wantErr: []string{"source address: ParseAddr"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stubBothFamilies(t)
			detectSource = vantage.DetectSource
			requireNoRun(t)
			args := append([]string{"run", "--payload", "-"}, tt.args...)
			runWith(t, testPayload, args...).RequireCode(t, 1).RequireOutEmpty(t).RequireErrContains(t, tt.wantErr...)
		})
	}
}

func TestHelp(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"run", "--help"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			res := runWith(t, "", args...).RequireCode(t, 0).RequireOutEmpty(t).RequireErrContains(t, "--payload FILE")
			for name, env := range envNames {
				res.RequireErrContains(t, "--"+name+" ", "(env: "+env+")")
			}
		})
	}
}

func TestOptions(t *testing.T) {
	tests := []struct {
		flag  string
		value string
		// other is a value the flag must win over.
		other string
		check func(engine.RunRequest, clitest.Result) bool
	}{
		{flag: "sourceaddr4", value: "203.0.113.4", other: "203.0.113.5", check: func(req engine.RunRequest, _ clitest.Result) bool {
			return *req.SourceAddr4 == "203.0.113.4"
		}},
		{flag: "sourceaddr6", value: "2001:db8::4", other: "2001:db8::5", check: func(req engine.RunRequest, _ clitest.Result) bool {
			return *req.SourceAddr6 == "2001:db8::4"
		}},
		{flag: "no-ipv4", value: "true", other: "false", check: func(req engine.RunRequest, _ clitest.Result) bool {
			return !*req.IPv4 && *req.IPv6
		}},
		{flag: "no-ipv6", value: "true", other: "false", check: func(req engine.RunRequest, _ clitest.Result) bool {
			return *req.IPv4 && !*req.IPv6
		}},
		{flag: "allow-non-global-targets", value: "true", other: "false", check: func(req engine.RunRequest, _ clitest.Result) bool {
			return *req.AllowNonGlobalTargets
		}},
		{flag: "badkeys-path", value: "/data/badkeys", other: "/other", check: func(req engine.RunRequest, _ clitest.Result) bool {
			return *req.BadkeysPath == "/data/badkeys"
		}},
		{flag: "log-format", value: "json", other: "text", check: func(_ engine.RunRequest, res clitest.Result) bool {
			return strings.Contains(res.Err, `"level":"WARN"`)
		}},
		{flag: "log-level", value: "error", other: "debug", check: func(_ engine.RunRequest, res clitest.Result) bool {
			return res.Err == ""
		}},
	}
	if len(tests) != len(envNames) {
		t.Fatalf("options tested = %d, want %d", len(tests), len(envNames))
	}
	for _, tt := range tests {
		for _, from := range []struct {
			name string
			args []string
			env  string
			want bool
		}{
			{name: "default"},
			{name: "flag", args: []string{"--" + tt.flag + "=" + tt.value}, want: true},
			{name: "environment", env: tt.value, want: true},
			{name: "flag before environment", args: []string{"--" + tt.flag + "=" + tt.value}, env: tt.other, want: true},
		} {
			t.Run(tt.flag+"/"+from.name, func(t *testing.T) {
				stubBothFamilies(t)
				t.Setenv(envNames[tt.flag], from.env)
				var req engine.RunRequest
				enginetest.Capture(t, &runEngine, &req)
				args := append([]string{"run", "--payload", "-"}, from.args...)
				res := runWith(t, testPayload, args...).RequireCode(t, 0)
				if got := tt.check(req, res); got != from.want {
					t.Errorf("option in effect = %t, want %t", got, from.want)
				}
			})
		}
	}
}

func TestInvalidEnvironment(t *testing.T) {
	stubBothFamilies(t)
	requireNoRun(t)
	t.Setenv("GONEMASTER_VANTAGE_NO_IPV6", "maybe")
	runWith(t, testPayload, "run", "--payload", "-").RequireCode(t, 1).RequireOutEmpty(t).
		RequireErrContains(t, `GONEMASTER_VANTAGE_NO_IPV6="maybe"`)
}

func TestNoServerDependency(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go tool")
	}
	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	const module = "codeberg.org/pawal/gonemaster/"
	deps := strings.Fields(string(out))
	if !slices.Contains(deps, module+"vantage") {
		t.Fatalf("dependencies = %d packages without vantage", len(deps))
	}
	for _, dep := range deps {
		if dep == module+"server" || strings.HasPrefix(dep, module+"server/") {
			t.Errorf("depends on %s", dep)
		}
	}
}
