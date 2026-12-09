package sml

import (
	"bytes"
	"encoding/binary"
	"os"
	"strings"
	"testing"

	gosml "github.com/andig/gosml"
)

// The synthetic fixture has a header-only FNN ID and a single signed int8
// power reading. Variants below change its measurement and renew both CRCs.
func testPowerFrame(t *testing.T, value []byte, count int) []byte {
	t.Helper()
	original, err := os.ReadFile("testdata/power-minus-one.sml")
	if err != nil {
		t.Fatal(err)
	}
	const responseHeader = 28
	body := bytes.Clone(original[8 : 8+responseHeader])
	if count < 16 {
		body = append(body, byte(0x70|count))
	} else {
		body = append(body, 0xf0|byte(count>>4), byte(count&15))
	}
	entry := append(bytes.Clone(original[8+responseHeader+1:8+responseHeader+1+14]), value...)
	entry = append(entry, 1)
	body = append(body, bytes.Repeat(entry, count)...)
	body = append(body, 1, 1)
	crc := gosml.Crc16Calculate(body, len(body))
	body = append(body, 0x63, byte(crc>>8), byte(crc), 0)
	pad := (-len(body)) & 3
	body = append(body, make([]byte, pad)...)
	body = bytes.ReplaceAll(body, escape, append(bytes.Clone(escape), escape...))
	frame := append(bytes.Clone(start), body...)
	frame = append(frame, 0x1b, 0x1b, 0x1b, 0x1b, 0x1a, byte(pad))
	return binary.BigEndian.AppendUint16(frame, gosml.Crc16Calculate(frame, len(frame)))
}

func TestSignedMeasurementsAndBoundaries(t *testing.T) {
	one := testPowerFrame(t, []byte{0x52, 0xff}, 1)
	large := testPowerFrame(t, []byte{0x54, 0xfe, 0xcb, 0xfd}, 32)
	if len(large) <= 512 {
		t.Fatalf("frame too small: %d bytes", len(large))
	}
	for _, input := range [][]byte{
		append(bytes.Clone(one), large...),
		append(append(bytes.Clone(one), one[:24]...), large...),
		append(append(append(bytes.Clone(one), one[:24]...), 0x1b), large...),
		append(append(bytes.Clone(one), large...), one[:24]...),
	} {
		got, err := ParseTelegrams(input)
		if err != nil || len(got) != 2 {
			t.Fatalf("got %d frames, error %v", len(got), err)
		}
		if len(got[0]) != 4 || got[0][0].Value != -1 || got[0][3].Raw != "LGZ-1" {
			t.Fatalf("signed int8/header ID: %+v", got[0])
		}
		if len(got[1]) != 35 || got[1][0].Value != -78851 {
			t.Fatalf("signed int24/long frame: first=%+v count=%d", got[1][0], len(got[1]))
		}
	}
}

func TestBooleanAndEscapedPayload(t *testing.T) {
	for _, value := range []byte{0, 1} {
		result, err := ParseFrames(testPowerFrame(t, []byte{0x42, value}, 1))
		if err != nil || len(result) == 0 || result[0].Bool == nil || *result[0].Bool != (value != 0) {
			t.Fatalf("SML boolean %d: %+v, %v", value, result, err)
		}
	}
	raw, err := ParseFrames(testPowerFrame(t, []byte{0x05, 0x1b, 0x1b, 0x1b, 0x1b}, 1))
	if err != nil || len(raw) == 0 || raw[0].Raw != "1b1b1b1b" {
		t.Fatalf("escaped value: %+v, %v", raw, err)
	}
}

func TestDecoderFieldBudget(t *testing.T) {
	d := decoder{data: []byte{0x72, 0x01, 0x01}, fieldsLeft: 2}
	if _, err := d.field(0); err == nil || !strings.Contains(err.Error(), "field limit") {
		t.Fatalf("field budget not enforced: %v", err)
	}
}
