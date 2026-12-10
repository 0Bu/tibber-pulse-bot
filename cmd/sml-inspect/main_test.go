package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/0Bu/tibber-pulse-bot/internal/sml"
	gosml "github.com/andig/gosml"
)

func buildSampleSMLFrame(powerValue ...byte) []byte {
	if len(powerValue) == 0 {
		powerValue = []byte{0x63, 0x01, 0x2C} // 300 W
	}
	msg := []byte{
		0x76,
		0x01,
		0x62, 0x00,
		0x62, 0x00,
		0x72,
		0x65, 0x00, 0x00, 0x07, 0x01,
		0x77,
		0x01,
		0x0B, 0x0A, 0x01, 'L', 'G', 'Z', 0x01, 0x04, 0xD6, 0xFF, 0xBE,
		0x01,
		0x01,
		0x72,
		0x77,
		0x07, 0x01, 0x00, 0x60, 0x01, 0x00, 0xFF,
		0x01,
		0x01,
		0x01,
		0x01,
		0x0B, 0x0A, 0x01, 'L', 'G', 'Z', 0x01, 0x04, 0xD6, 0xFF, 0xBE,
		0x01,
		0x77,
		0x07, 0x01, 0x00, 0x10, 0x07, 0x00, 0xFF,
		0x01,
		0x01,
		0x62, 0x1B,
		0x52, 0x00,
	}
	msg = append(msg, powerValue...)
	msg = append(msg, 0x01, 0x01, 0x01, 0x63, 0x00, 0x00, 0x00)
	crc := gosml.Crc16Calculate(msg[:len(msg)-4], len(msg)-4)
	msg[len(msg)-3] = byte(crc >> 8)
	msg[len(msg)-2] = byte(crc & 0xFF)

	pad := (4 - (len(msg) % 4)) % 4
	for i := 0; i < pad; i++ {
		msg = append(msg, 0x00)
	}

	startSeq := []byte{0x1b, 0x1b, 0x1b, 0x1b, 0x01, 0x01, 0x01, 0x01}
	endSeq := []byte{0x1b, 0x1b, 0x1b, 0x1b, 0x1a, byte(pad), 0x00, 0x00}

	frame := append(startSeq, msg...)
	frame = append(frame, endSeq...)
	return frame
}

func TestSMLInspectHexDecode(t *testing.T) {
	frame := buildSampleSMLFrame()
	hexStr := hex.EncodeToString(frame)
	if len(hexStr) == 0 {
		t.Fatal("empty hex string")
	}

	decoded, err := hex.DecodeString(hexStr)
	if err != nil {
		t.Fatalf("hex decode failed: %v", err)
	}

	readings, err := sml.ParseFrames(decoded)
	if err != nil {
		t.Fatalf("ParseFrames failed: %v", err)
	}

	if len(readings) != 4 {
		t.Fatalf("got %d readings, want 4", len(readings))
	}
	if readings[1].Name != "manufacturer" || readings[1].Raw != "LGZ" {
		t.Errorf("manufacturer = %+v, want LGZ", readings[1])
	}
	if readings[2].Name != "meter_serial" || readings[2].Raw != "LGZ-81199038" {
		t.Errorf("meter_serial = %+v, want LGZ-81199038", readings[2])
	}
	if readings[3].Name != "power_total" || readings[3].Value != 300 {
		t.Errorf("power_total = %+v, want 300", readings[3])
	}
}

func TestRunTypedValues(t *testing.T) {
	for _, tc := range []struct {
		name  string
		wire  []byte
		field string
		value any
		text  string
	}{
		{"empty octets", []byte{0x01}, "Raw", "", `""`},
		{"numeric zero", []byte{0x62, 0}, "Value", float64(0), "0.000 W"},
		{"boolean false", []byte{0x42, 0}, "Bool", false, "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := hex.EncodeToString(buildSampleSMLFrame(tc.wire...))
			var stdout, stderr strings.Builder
			if code := run([]string{"-hex", input}, nil, &stdout, &stderr); code != 0 {
				t.Fatalf("table: %s", stderr.String())
			}
			if !strings.Contains(stdout.String(), tc.text) {
				t.Fatalf("missing %q in table: %s", tc.text, stdout.String())
			}
			stdout.Reset()
			if code := run([]string{"-hex", input, "-json"}, nil, &stdout, &stderr); code != 0 {
				t.Fatalf("json: %s", stderr.String())
			}
			var rows []map[string]any
			if err := json.Unmarshal([]byte(stdout.String()), &rows); err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				if row["Name"] != "power_total" {
					continue
				}
				if got := row[tc.field]; got != tc.value {
					t.Fatalf("%s = %#v, want %#v", tc.field, got, tc.value)
				}
				if tc.field == "Raw" {
					if _, hasNumber := row["Value"]; hasNumber || row["EmptyOctets"] != true {
						t.Fatalf("empty octet reading: %v", row)
					}
				}
				return
			}
			t.Fatal("power_total missing from JSON")
		})
	}
}

func TestRunCLI(t *testing.T) {
	frame := buildSampleSMLFrame()
	hexStr := hex.EncodeToString(frame)

	t.Run("with -hex flag outputs table", func(t *testing.T) {
		var stdout, stderr strings.Builder
		code := run([]string{"-hex", hexStr}, nil, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("run returned %d, stderr: %s", code, stderr.String())
		}
		out := stdout.String()
		if !strings.Contains(out, "power_total") || !strings.Contains(out, "LGZ-81199038") {
			t.Errorf("unexpected stdout: %s", out)
		}
	})

	t.Run("with -json flag outputs JSON", func(t *testing.T) {
		var stdout, stderr strings.Builder
		code := run([]string{"-hex", hexStr, "-json"}, nil, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("run returned %d, stderr: %s", code, stderr.String())
		}
		out := stdout.String()
		if !strings.Contains(out, `"power_total"`) || !strings.Contains(out, `"LGZ-81199038"`) {
			t.Errorf("unexpected json output: %s", out)
		}
	})

	t.Run("with positional hex argument", func(t *testing.T) {
		var stdout, stderr strings.Builder
		code := run([]string{hexStr}, nil, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("run returned %d, stderr: %s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "power_total") {
			t.Errorf("expected power_total in output: %s", stdout.String())
		}
	})

	t.Run("with stdin input", func(t *testing.T) {
		var stdout, stderr strings.Builder
		stdin := strings.NewReader(hexStr)
		code := run([]string{}, stdin, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("run returned %d, stderr: %s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "power_total") {
			t.Errorf("expected power_total in output: %s", stdout.String())
		}
	})

	t.Run("with invalid hex string returns code 1", func(t *testing.T) {
		var stdout, stderr strings.Builder
		code := run([]string{"-hex", "not-a-hex-string"}, nil, &stdout, &stderr)
		if code != 1 {
			t.Errorf("want code 1 for invalid hex, got %d", code)
		}
		if !strings.Contains(stderr.String(), "error decoding hex") {
			t.Errorf("unexpected stderr: %s", stderr.String())
		}
	})

	t.Run("with empty input returns code 1", func(t *testing.T) {
		var stdout, stderr strings.Builder
		code := run([]string{}, nil, &stdout, &stderr)
		if code != 1 {
			t.Errorf("want code 1 for empty input, got %d", code)
		}
		if !strings.Contains(stderr.String(), "Usage:") {
			t.Errorf("unexpected stderr: %s", stderr.String())
		}
	})

	t.Run("with -file flag pointing to valid hex file", func(t *testing.T) {
		tmpFile, err := os.CreateTemp("", "sml-test-*.hex")
		if err != nil {
			t.Fatal(err)
		}
		defer os.Remove(tmpFile.Name())
		_, _ = tmpFile.WriteString(hexStr)
		_ = tmpFile.Close()

		var stdout, stderr strings.Builder
		code := run([]string{"-file", tmpFile.Name()}, nil, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("run returned %d, stderr: %s", code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "power_total") {
			t.Errorf("expected power_total in output: %s", stdout.String())
		}
	})

	t.Run("with -file flag pointing to missing file returns 1", func(t *testing.T) {
		var stdout, stderr strings.Builder
		code := run([]string{"-file", "/nonexistent/sml/file.hex"}, nil, &stdout, &stderr)
		if code != 1 {
			t.Errorf("want code 1 for missing file, got %d", code)
		}
		if !strings.Contains(stderr.String(), "error reading file") {
			t.Errorf("unexpected stderr: %s", stderr.String())
		}
	})

	t.Run("terminal stdin without arguments returns usage cleanly", func(t *testing.T) {
		var stdout, stderr strings.Builder
		// Use os.Stdin to test terminal/unpiped path
		code := run([]string{}, os.Stdin, &stdout, &stderr)
		if code != 1 {
			t.Errorf("want code 1 for terminal stdin, got %d", code)
		}
		if !strings.Contains(stderr.String(), "Usage:") {
			t.Errorf("expected Usage in stderr, got: %s", stderr.String())
		}
	})
}

func TestSlowPipePreservesAllTelegrams(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		frame := buildSampleSMLFrame()
		reader, writer := io.Pipe()
		defer reader.Close()
		go func() {
			defer writer.Close()
			if _, err := writer.Write(frame); err != nil {
				return
			}
			time.Sleep(4 * time.Second)
			_, _ = writer.Write(frame)
		}()

		var stdout, stderr strings.Builder
		code := run(nil, reader, &stdout, &stderr)
		if code != 0 || strings.Count(stdout.String(), "power_total") != 2 {
			t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
		}
	})
}

func TestInspectionIOErrors(t *testing.T) {
	failure := errors.New("test I/O failure")
	t.Run("stdin read", func(t *testing.T) {
		var stderr strings.Builder
		got := run(nil, iotest.ErrReader(failure), io.Discard, &stderr)
		if got != 1 || !strings.Contains(stderr.String(), "error reading stdin: "+failure.Error()) {
			t.Fatalf("exit %d, stderr %q", got, stderr.String())
		}
	})
	t.Run("table write", func(t *testing.T) {
		r, w := io.Pipe()
		r.CloseWithError(failure)
		defer w.Close()
		var stderr strings.Builder
		got := run([]string{"-hex", hex.EncodeToString(buildSampleSMLFrame())}, nil, w, &stderr)
		if got != 1 || !strings.Contains(stderr.String(), "error writing table: "+failure.Error()) {
			t.Fatalf("exit %d, stderr %q", got, stderr.String())
		}
	})
}
