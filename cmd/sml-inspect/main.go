package main

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/0Bu/tibber-pulse-bot/internal/sml"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sml-inspect", flag.ContinueOnError)
	fs.SetOutput(stderr)
	hexArg := fs.String("hex", "", "Hex-encoded SML telegram to decode")
	fileArg := fs.String("file", "", "Path to SML file (binary or hex)")
	jsonOutput := fs.Bool("json", false, "Output readings as JSON")

	if err := fs.Parse(args); err != nil {
		return 1
	}

	var payload []byte
	var err error

	switch {
	case *hexArg != "":
		payload, err = decodeHexInput(*hexArg)
		if err != nil {
			fmt.Fprintf(stderr, "error decoding hex string: %v\n", err)
			return 1
		}
	case *fileArg != "":
		data, err := os.ReadFile(*fileArg)
		if err != nil {
			fmt.Fprintf(stderr, "error reading file %s: %v\n", *fileArg, err)
			return 1
		}
		payload = decodeInput(data)
	case fs.NArg() > 0:
		// First non-flag positional argument treated as hex string.
		payload, err = decodeHexInput(fs.Arg(0))
		if err != nil {
			fmt.Fprintf(stderr, "error decoding hex argument: %v\n", err)
			return 1
		}
	default:
		data, err := readStdin(stdin)
		if err != nil {
			fmt.Fprintf(stderr, "error reading stdin: %v\n", err)
			return 1
		}
		if len(data) == 0 {
			fmt.Fprintln(stderr, "Usage: sml-inspect [-hex <hex-string> | -file <path> | stdin | <hex-string>]")
			fs.PrintDefaults()
			return 1
		}
		payload = decodeInput(data)
	}

	readings, err := sml.ParseFrames(payload)
	if len(readings) == 0 {
		if err != nil {
			fmt.Fprintf(stderr, "sml parse error (payload %d bytes): %v\n", len(payload), err)
		} else {
			fmt.Fprintf(stderr, "no SML readings found in %d bytes payload\n", len(payload))
		}
		return 1
	}

	if *jsonOutput {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(readings); err != nil {
			fmt.Fprintf(stderr, "json encode error: %v\n", err)
			return 1
		}
		return 0
	}

	if err := writeTable(stdout, readings, len(payload)); err != nil {
		fmt.Fprintf(stderr, "error writing table: %v\n", err)
		return 1
	}
	return 0
}

func decodeHexInput(s string) ([]byte, error) {
	return hex.DecodeString(strings.Join(strings.Fields(s), ""))
}

func writeTable(w io.Writer, readings []sml.Reading, payloadLen int) error {
	table := bufio.NewWriter(w)
	fmt.Fprintf(table, "Decoded %d readings from %d bytes payload:\n", len(readings), payloadLen)
	fmt.Fprintf(table, "%-24s %-20s %-15s %s\n", "NAME", "OBIS", "VALUE", "RAW")
	fmt.Fprintln(table, strings.Repeat("-", 75))
	for _, r := range readings {
		valStr, raw := formatReadingColumns(r)
		fmt.Fprintf(table, "%-24s %-20s %-15s %s\n", r.Name, r.OBIS, valStr, raw)
	}
	return table.Flush()
}

func formatReadingColumns(r sml.Reading) (value, raw string) {
	switch {
	case r.EmptyOctets:
		return "", `""`
	case r.Bool != nil:
		return fmt.Sprint(*r.Bool), r.Raw
	case r.Raw != "":
		return "", r.Raw
	case r.Unit != "":
		return fmt.Sprintf("%.3f %s", r.Value, r.Unit), ""
	default:
		return fmt.Sprintf("%.3f", r.Value), ""
	}
}

// A file or pipe can contain either a raw capture or whitespace-separated hex.
func decodeInput(data []byte) []byte {
	if decoded, err := decodeHexInput(string(data)); err == nil && len(decoded) >= 16 {
		return decoded
	}
	return data
}

func readStdin(r io.Reader) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	if f, ok := r.(*os.File); ok {
		stat, err := f.Stat()
		if err != nil {
			return nil, err
		}
		if stat.Mode()&os.ModeCharDevice != 0 {
			return nil, nil
		}
	}
	// EOF delimits the batch, which can contain several telegrams.
	return io.ReadAll(r)
}
