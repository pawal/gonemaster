// Command gonemaster-vantage runs one payload of the vantage node protocol and writes its report.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"codeberg.org/pawal/gonemaster/engine"
	"codeberg.org/pawal/gonemaster/vantage"
)

const usageText = `Usage: gonemaster-vantage run --payload FILE [options]

Runs one payload and writes one report to standard output.

Options:
  --payload FILE              Payload file, - for standard input (required)
  --sourceaddr4 ADDR          IPv4 source address (env: GONEMASTER_VANTAGE_SOURCEADDR4)
  --sourceaddr6 ADDR          IPv6 source address (env: GONEMASTER_VANTAGE_SOURCEADDR6)
  --no-ipv4                   Disable IPv4 queries (env: GONEMASTER_VANTAGE_NO_IPV4)
  --no-ipv6                   Disable IPv6 queries (env: GONEMASTER_VANTAGE_NO_IPV6)
  --allow-non-global-targets  Let a payload allow queries to non-global addresses
                              (env: GONEMASTER_VANTAGE_ALLOW_NON_GLOBAL_TARGETS)
  --badkeys-path PATH         Badkeys blocklist directory, default /usr/share/gonemaster/badkeys
                              (env: GONEMASTER_VANTAGE_BADKEYS_PATH)
  --log-format FORMAT         text (default) or json (env: GONEMASTER_LOG_FORMAT)
  --log-level LEVEL           debug, info (default), warn or error (env: GONEMASTER_LOG_LEVEL)
  -h, --help                  Show help

Exit codes:
  0 A report was written
  1 No report was written
`

// envNames maps each flag to its environment variable.
var envNames = map[string]string{
	"sourceaddr4":              "GONEMASTER_VANTAGE_SOURCEADDR4",
	"sourceaddr6":              "GONEMASTER_VANTAGE_SOURCEADDR6",
	"no-ipv4":                  "GONEMASTER_VANTAGE_NO_IPV4",
	"no-ipv6":                  "GONEMASTER_VANTAGE_NO_IPV6",
	"allow-non-global-targets": "GONEMASTER_VANTAGE_ALLOW_NON_GLOBAL_TARGETS",
	"badkeys-path":             "GONEMASTER_VANTAGE_BADKEYS_PATH",
	"log-format":               "GONEMASTER_LOG_FORMAT",
	"log-level":                "GONEMASTER_LOG_LEVEL",
}

// Replaced in tests.
var (
	runEngine    = engine.Run
	detectSource = vantage.DetectSource
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, in io.Reader, out, errOut io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(errOut, usageText)
		return 1
	}
	switch args[0] {
	case "run":
		return runPayload(args[1:], in, out, errOut)
	case "-h", "-help", "--help":
		fmt.Fprint(errOut, usageText)
		return 0
	default:
		fmt.Fprintf(errOut, "unknown subcommand %q\n%s", args[0], usageText)
		return 1
	}
}

func runPayload(args []string, in io.Reader, out, errOut io.Writer) int {
	var payloadPath, logFormat string
	var noIPv4, noIPv6 bool
	var logLevel slog.Level
	opts := vantage.Options{Engine: runEngine}

	fs := flag.NewFlagSet("gonemaster-vantage run", flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() { fmt.Fprint(errOut, usageText) }
	fs.StringVar(&payloadPath, "payload", "", "")
	fs.StringVar(&opts.SourceAddr4, "sourceaddr4", "", "")
	fs.StringVar(&opts.SourceAddr6, "sourceaddr6", "", "")
	fs.BoolVar(&noIPv4, "no-ipv4", false, "")
	fs.BoolVar(&noIPv6, "no-ipv6", false, "")
	fs.BoolVar(&opts.AllowNonGlobalTargets, "allow-non-global-targets", false, "")
	fs.StringVar(&opts.BadkeysPath, "badkeys-path", "/usr/share/gonemaster/badkeys", "")
	fs.StringVar(&logFormat, "log-format", "text", "")
	fs.TextVar(&logLevel, "log-level", slog.LevelInfo, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}
	if err := applyEnv(fs); err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}

	handlerOptions := &slog.HandlerOptions{Level: logLevel}
	switch logFormat {
	case "text":
		opts.Logger = slog.New(slog.NewTextHandler(errOut, handlerOptions))
	case "json":
		opts.Logger = slog.New(slog.NewJSONHandler(errOut, handlerOptions))
	default:
		fmt.Fprintf(errOut, "--log-format %q must be text or json\n", logFormat)
		return 1
	}
	switch {
	case fs.NArg() > 0:
		fmt.Fprintf(errOut, "unexpected argument %q\n", fs.Arg(0))
		return 1
	case payloadPath == "":
		fmt.Fprintln(errOut, "--payload is required")
		return 1
	case opts.BadkeysPath == "":
		fmt.Fprintln(errOut, "--badkeys-path must not be empty")
		return 1
	}

	if err := writeReport(payloadPath, in, out, opts, noIPv4, noIPv6); err != nil {
		opts.Logger.Error("no report", "err", err)
		return 1
	}
	return 0
}

// applyEnv sets every flag absent from the command line from its environment variable.
func applyEnv(fs *flag.FlagSet) error {
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	for name, env := range envNames {
		value := os.Getenv(env)
		if given[name] || value == "" {
			continue
		}
		if err := fs.Set(name, value); err != nil {
			return fmt.Errorf("%s=%q: %w", env, value, err)
		}
	}
	return nil
}

func writeReport(payloadPath string, in io.Reader, out io.Writer, opts vantage.Options, noIPv4, noIPv6 bool) error {
	var err error
	if opts.Sources.IPv4, err = source(opts.Logger, "udp4", opts.SourceAddr4); err != nil {
		return err
	}
	if opts.Sources.IPv6, err = source(opts.Logger, "udp6", opts.SourceAddr6); err != nil {
		return err
	}
	if noIPv4 {
		opts.Sources.IPv4 = ""
	}
	if noIPv6 {
		opts.Sources.IPv6 = ""
	}
	if opts.Sources == (vantage.Sources{}) {
		return errors.New("neither IPv4 nor IPv6 is usable on this host with these options")
	}

	text, err := readPayload(payloadPath, in)
	if err != nil {
		return err
	}
	payload, err := vantage.ParsePayload(text)
	if err != nil {
		return err
	}
	report, err := vantage.Run(context.Background(), payload, opts)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(report)
}

// source detects the source address of one family and logs a configured address that is not usable.
func source(logger *slog.Logger, network, configured string) (string, error) {
	addr, err := detectSource(network, configured)
	if err == nil && addr == "" && configured != "" {
		logger.Warn("configured source address is not usable", "network", network, "address", configured)
	}
	return addr, err
}

func readPayload(path string, in io.Reader) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(in)
	}
	return os.ReadFile(path)
}
