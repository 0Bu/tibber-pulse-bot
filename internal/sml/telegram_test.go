package sml

import (
	"bytes"
	"encoding/binary"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	gosml "github.com/andig/gosml"
)

// A synthetic DZG-style OpenResponse with a valid message checksum.
var testOpenResponse = []byte{
	0x76, 2, 1, 0x62, 0, 0x62, 0, 0x72, 0x63, 1, 1,
	0x76, 1, 1, 2, '1', 2, '2', 1, 1, 0x63, 0xff, 0xff, 0,
}

// The synthetic fixture has a header-only FNN ID and a single signed int8
// power reading. Variants below change its measurement and renew both CRCs.
func testPowerFrame(t *testing.T, value []byte, count int) []byte {
	t.Helper()
	return testPowerValues(t, slices.Repeat([][]byte{value}, count)...)
}

func testPowerValues(t *testing.T, values ...[]byte) []byte {
	t.Helper()
	original, err := os.ReadFile("testdata/power-minus-one.sml")
	if err != nil {
		t.Fatal(err)
	}
	const responseHeader = 28
	body := bytes.Clone(original[8 : 8+responseHeader])
	count := len(values)
	if count < 16 {
		body = append(body, byte(0x70|count))
	} else {
		body = append(body, 0xf0|byte(count>>4), byte(count&15))
	}
	entryHeader := original[8+responseHeader+1 : 8+responseHeader+1+14]
	for _, value := range values {
		body = append(body, entryHeader...)
		body = append(body, value...)
		body = append(body, 1)
	}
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

func TestTruncatedFooterPreservesNextTelegram(t *testing.T) {
	first := testPowerFrame(t, []byte{0x52, 1}, 1)
	second := testPowerFrame(t, []byte{0x52, 2}, 1)
	for missing := 1; missing <= 4; missing++ {
		payload := append(bytes.Clone(first[:len(first)-missing]), second...)
		got, err := ParseTelegrams(payload)
		if err != nil || len(got) != 1 || got[0][0].Value != 2 {
			t.Errorf("%d missing footer bytes: telegrams %v, error %v", missing, got, err)
		}
	}
}

func TestFourByteTransportPadding(t *testing.T) {
	first := testPowerFrame(t, []byte{0x52, 1}, 1)
	if first[len(first)-3] != 0 {
		t.Fatal("expected a four-byte-aligned SML file")
	}
	// A DZG meter sends an entire block of zero padding for an aligned file.
	padded := bytes.Join([][]byte{first[:len(first)-8], {0, 0, 0, 0}, first[len(first)-8:]}, nil)
	padded[len(padded)-3] = 4
	binary.BigEndian.PutUint16(padded[len(padded)-2:], gosml.Crc16Calculate(padded, len(padded)-2))
	second := testPowerFrame(t, []byte{0x52, 2}, 1)
	got, err := ParseTelegrams(bytes.Join([][]byte{padded, second}, nil))
	if err != nil || len(got) != 2 || got[0][0].Value != 1 || got[1][0].Value != 2 {
		t.Fatalf("padded file and successor: %v, %v", got, err)
	}
	for _, invalid := range []string{"nonzero padding", "wrong checksum"} {
		damaged := bytes.Clone(padded)
		if invalid == "nonzero padding" {
			damaged[len(damaged)-9] = 1
			binary.BigEndian.PutUint16(damaged[len(damaged)-2:], gosml.Crc16Calculate(damaged, len(damaged)-2))
		} else {
			damaged[len(damaged)-1] ^= 1
		}
		if got, err := ParseTelegrams(damaged); err == nil || len(got) != 0 {
			t.Errorf("%s: frames %v, error %v", invalid, got, err)
		}
	}
}

func TestStructuredTimePreservesScalarReadings(t *testing.T) {
	first, last := []byte{0x52, 7}, []byte{0x52, 9}
	// SML 1.04 ListType.smlTime containing a seconds index.
	structured := []byte{0x72, 0x62, 1, 0x72, 0x62, 1, 0x65, 0, 0x1e, 0x3f, 0x50}
	frame := testPowerValues(t, first, structured, last)
	rows, err := ParseFrames(frame)
	if err != nil || len(rows) != 5 || rows[0].Value != 7 || rows[1].Value != 9 {
		t.Fatalf("mixed list: %v, error %v", rows, err)
	}
	invalidChoice := bytes.Clone(structured)
	invalidChoice[1] = 0x52                             // a CHOICE tag must be unsigned
	truncatedValue := []byte{0x72, 0x62, 1, 0x8f, 0x0f} // declares 255 octets
	badCRC := bytes.Clone(frame)
	badCRC[len(badCRC)-8-int(badCRC[len(badCRC)-3])-2] ^= 1
	binary.BigEndian.PutUint16(badCRC[len(badCRC)-2:], gosml.Crc16Calculate(badCRC, len(badCRC)-2))
	for _, invalid := range [][]byte{
		testPowerValues(t, first, invalidChoice, last),
		testPowerValues(t, first, truncatedValue, last),
		badCRC,
	} {
		if got, err := ParseFrames(invalid); err == nil || len(got) != 0 {
			t.Errorf("invalid message: readings %v, error %v", got, err)
		}
	}
}

func TestValidChecksumOverlappingNextStart(t *testing.T) {
	// This real CRC ends in an escape byte, as on the ISKRA MT691.
	first := testPowerFrame(t, []byte{0x52, 0xd2}, 1)
	if first[len(first)-1] != 0x1b {
		t.Fatalf("fixture transport CRC %x must end in 1b", first[len(first)-2:])
	}
	second := testPowerFrame(t, []byte{0x52, 2}, 1)
	third := testPowerFrame(t, []byte{0x52, 3}, 1)
	another := testPowerFrame(t, []byte{0x63, 0, 0x7f}, 1)
	if another[len(another)-1] != 0x1b {
		t.Fatal("second overlapping checksum fixture must end in 1b")
	}
	// A damaged CloseResponse follows the good GetListResponse. Its correct
	// checksum would be 39b3. The 20-byte message leaves the padding unchanged.
	badClose := []byte{0x76, 5, 0, 0, 0, 2, 0x62, 0, 0x62, 0, 0x72, 0x63, 2, 1, 0x71, 1, 0x63, 0x39, 0xb2, 0}
	padStart := len(second) - 8 - int(second[len(second)-3])
	partial := bytes.Join([][]byte{second[:padStart], badClose, second[padStart:]}, nil)
	binary.BigEndian.PutUint16(partial[len(partial)-2:], gosml.Crc16Calculate(partial, len(partial)-2))
	badList := bytes.Clone(second)
	badList[padStart-2] ^= 1
	binary.BigEndian.PutUint16(badList[len(badList)-2:], gosml.Crc16Calculate(badList, len(badList)-2))
	openedBadList := bytes.Join([][]byte{start, testOpenResponse, badList[len(start):]}, nil)
	binary.BigEndian.PutUint16(openedBadList[len(openedBadList)-2:], gosml.Crc16Calculate(openedBadList, len(openedBadList)-2))
	tornBadEnd := bytes.Clone(partial[:len(partial)-4])
	tornBadEnd[padStart+len(badClose)-2] ^= 1 // restore the close checksum
	tornBadEnd[padStart+len(badClose)-1] = 1  // damage the end-of-message field
	shortStart := second[1:12]
	for _, test := range []struct {
		name  string
		parts [][]byte
		want  []float64
	}{
		{"complete first before partial second", [][]byte{first, shortStart}, []float64{-46}},
		{"recover subsequent full frame", [][]byte{first, shortStart, third}, []float64{-46, 3}},
		{"torn first before complete second", [][]byte{first[:len(first)-1], second}, []float64{2}},
		{"successive checksum overlaps", [][]byte{first[:len(first)-1], another, shortStart}, []float64{127}},
		{"later frame recovered from inside torn successor", [][]byte{first, second[1 : len(second)-4], third}, []float64{-46, 3}},
		{"usable message before a malformed message in successor", [][]byte{first[:len(first)-1], partial}, []float64{2}},
		{"recovered readings before a damaged close", [][]byte{first[:len(first)-4], partial}, []float64{2}},
		{"independent first and recovered readings before a damaged close", [][]byte{first, second[1 : len(second)-4], partial}, []float64{-46, 2}},
		{"two torn frames before a damaged list", [][]byte{first[:len(first)-4], partial[:len(partial)-4], badList}, nil},
		{"independent first before a torn frame and damaged list", [][]byte{first, partial[1 : len(partial)-4], badList}, []float64{-46}},
		{"valid open after torn frame with a damaged end", [][]byte{tornBadEnd, openedBadList}, nil},
		{"independent first before torn frame and valid open", [][]byte{first, tornBadEnd[1:], openedBadList}, []float64{-46}},
		{"two full frames", [][]byte{first, second}, []float64{-46, 2}},
	} {
		t.Run(test.name, func(t *testing.T) {
			frames, err := ParseTelegrams(bytes.Join(test.parts, nil))
			wantErr := len(test.want) == 0
			if (err != nil) != wantErr || len(frames) != len(test.want) {
				t.Fatalf("got %d frames, want %d, error %v", len(frames), len(test.want), err)
			}
			for i, want := range test.want {
				if frames[i][0].Value != want {
					t.Errorf("frame %d power %v, want %v", i, frames[i][0].Value, want)
				}
			}
		})
	}
}

// A meter's octet string can contain the start sequence as ordinary data.
// Its escaped wire encoding also occurs when two frames meet at a torn footer.
func TestStartSequenceInOctetString(t *testing.T) {
	value := append([]byte{9}, start...)
	frame := testPowerFrame(t, value, 1)
	// These meters use a variant transport CRC. Even escape bytes in the
	// checksum must not hide the start of the next complete frame.
	copy(frame[len(frame)-2:], []byte{0x1b, 0x1b})
	got, err := ParseTelegrams(bytes.Repeat(frame, 2))
	if err != nil || len(got) != 2 {
		t.Fatalf("telegram count %d, error %v", len(got), err)
	}
	for _, readings := range got {
		if readings[0].Raw != "1b1b1b1b01010101" {
			t.Errorf("escaped reading: %+v", readings[0])
		}
	}
}

func TestDamagedMessageKeepsEmbeddedTelegramInOctets(t *testing.T) {
	first := testPowerFrame(t, []byte{0x52, 6}, 1)
	inner := testPowerFrame(t, []byte{0x52, 99}, 1)
	innerMessage := inner[len(start) : len(inner)-8-int(inner[len(inner)-3])]
	for _, embedded := range [][]byte{
		bytes.Join([][]byte{start, testOpenResponse}, nil),
		bytes.Join([][]byte{start, testOpenResponse, innerMessage}, nil),
	} {
		length := len(embedded) + 2
		octets := append([]byte{0x80 | byte(length>>4), byte(length & 15)}, embedded...)
		second := testPowerFrame(t, octets, 1)
		// The first message needs no padding. Keep the second message's
		// padding and footer, but damage its trailer after the octet value.
		for _, offset := range []int{1, 2, 4} {
			wire := bytes.Join([][]byte{first[:len(first)-8], second[len(start):]}, nil)
			wire[len(wire)-8-int(wire[len(wire)-3])-offset] ^= 1
			binary.BigEndian.PutUint16(wire[len(wire)-2:], gosml.Crc16Calculate(wire, len(wire)-2))
			got, err := ParseTelegrams(wire)
			if err != nil || len(got) != 1 || len(got[0]) != 4 || got[0][0].Value != 6 {
				t.Fatalf("embedded %d bytes, trailer offset %d: readings %v, error %v", len(embedded), offset, got, err)
			}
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

func TestDamagedMessageBeforeTruncatedFooter(t *testing.T) {
	// Both values contain a marker-like sequence. A failed parse must
	// recover the second frame without treating either value as a frame.
	octets := append([]byte{9}, start...)
	first := testPowerFrame(t, octets, 1)
	second := testPowerFrame(t, octets, 2)
	pad := int(first[len(first)-3])
	first[len(first)-8-pad-2] ^= 1 // corrupt the first message's checksum
	input := append(bytes.Clone(first[:len(first)-4]), second...)
	frames, err := ParseTelegrams(input)
	if err != nil || len(frames) != 1 {
		t.Fatalf("got %d frames, error %v", len(frames), err)
	}
	if len(frames[0]) != 5 || frames[0][0].Raw != "1b1b1b1b01010101" || frames[0][1].Raw != frames[0][0].Raw {
		t.Fatalf("expected both values of the intact frame, got %+v", frames[0])
	}
}

func TestIncompleteFrameBeforeBadMessage(t *testing.T) {
	first := testPowerFrame(t, []byte{0x52, 1}, 1)
	second := testPowerFrame(t, []byte{0x52, 2}, 1)
	pad := int(second[len(second)-3])
	second[len(second)-8-pad-2] ^= 1
	frames, err := ParseTelegrams(append(bytes.Clone(first[:len(first)-4]), second...))
	if err == nil || len(frames) != 0 {
		t.Fatalf("published from incomplete or corrupt frames: %v, error %v", frames, err)
	}
}

func TestDecoderFieldBudget(t *testing.T) {
	d := decoder{data: []byte{0x72, 0x01, 0x01}, fieldsLeft: 2}
	if _, err := d.field(0); err == nil || !strings.Contains(err.Error(), "field limit") {
		t.Fatalf("field budget not enforced: %v", err)
	}
}

func TestResponseHeaderAndOBISIdentifiers(t *testing.T) {
	serverOBIS := []byte{7, 1, 0, 96, 1, 0, 255}
	deviceOBIS := []byte{7, 1, 0, 0, 0, 9, 255}
	const raw = "0a014c475a0104d6ffbe"
	for _, tc := range []struct {
		name         string
		explicitOBIS []byte
		changeHeader bool
		want         map[string]string
	}{
		{"matching header establishes alias without changing raw identity", deviceOBIS, false, map[string]string{"device_id": raw, "server_id": raw}},
		{"different device ID keeps established precedence", deviceOBIS, true, map[string]string{"device_id": raw}},
		{"explicit server ID overrides a different header", serverOBIS, true, map[string]string{"server_id": raw, "meter_serial": "LGZ-81199038", "manufacturer": "LGZ"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := buildTestSMLFrame()
			entry := bytes.Index(frame, serverOBIS)
			copy(frame[entry:], tc.explicitOBIS)
			if tc.changeHeader {
				id := []byte{0x0b, 0x0a, 1, 'L', 'G', 'Z', 1, 4, 0xd6, 0xff, 0xbe}
				headerID := bytes.Index(frame[:entry], id)
				frame[headerID+len(id)-1]++
			}
			msg := frame[8 : len(frame)-8-int(frame[len(frame)-3])]
			binary.BigEndian.PutUint16(msg[len(msg)-3:], gosml.Crc16Calculate(msg, len(msg)-4))
			binary.BigEndian.PutUint16(frame[len(frame)-2:], gosml.Crc16Calculate(frame, len(frame)-2))
			readings, err := ParseFrames(frame)
			if err != nil {
				t.Fatal(err)
			}
			ids := map[string]string{}
			for _, r := range readings {
				if r.Raw == "" {
					continue
				}
				if _, ok := ids[r.Name]; ok {
					t.Fatalf("duplicate identifier %q", r.Name)
				}
				ids[r.Name] = r.Raw
			}
			if !maps.Equal(ids, tc.want) {
				t.Fatalf("identifiers %v, want %v", ids, tc.want)
			}
		})
	}
}
