package sml

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	gosml "github.com/andig/gosml"
)

// Reading is a single OBIS value extracted from an SML frame.
type Reading struct {
	OBIS        string  // human-readable OBIS code, e.g. "1-0:1.8.0*255"
	Name        string  // mnemonic name (e.g. "energy_import_total"), empty if unknown
	Value       float64 // scaled numeric value, when numeric
	Bool        *bool   `json:",omitempty"` // set for SML booleans, including false
	Raw         string  // hex string for octet-string values (e.g. serial number)
	EmptyOctets bool    `json:",omitempty"` // Empty wire string; Raw also defaults to "" for numbers.
	Unit        string  // unit symbol (W, Wh, V, A, Hz, ...) or empty
}

// MarshalJSON retains the inspection format for existing values. An empty
// octet string has a Raw field and no numeric Value, distinct from zero.
func (r Reading) MarshalJSON() ([]byte, error) {
	type fields Reading
	if !r.EmptyOctets {
		return json.Marshal(fields(r))
	}
	return json.Marshal(struct {
		fields
		Value *float64 `json:",omitempty"`
	}{fields: fields(r)})
}

// ParseFrames returns the flattened readings used by the inspection CLI.
func ParseFrames(payload []byte) ([]Reading, error) {
	telegrams, err := ParseTelegrams(payload)
	var out []Reading
	for _, readings := range telegrams {
		out = append(out, readings...)
	}
	return out, err
}

func entryToReading(e gosml.ListEntry) Reading {
	obis := obisString(e.ObjName)
	r := Reading{
		OBIS: obis,
		Name: obisName(e.ObjName),
		Unit: unitSymbol(e.Unit),
	}
	switch e.Value.Typ & gosml.TYPEFIELD {
	case gosml.TYPEBOOLEAN:
		r.Bool = &e.Value.DataBoolean
	case gosml.TYPEINTEGER:
		scaler := int(e.Scaler)
		r.Value = float64(e.Value.DataInt) * math.Pow10(scaler)
	case gosml.TYPEUNSIGNED:
		scaler := int(e.Scaler)
		val := float64(e.Value.DataInt)
		// gosml casts 16-bit and 32-bit unsigned numbers to signed int16/int32;
		// restore true unsigned value when the MSB is set.
		if e.Value.DataInt < 0 {
			switch e.Value.Typ & 0x0F {
			case 1:
				val = float64(uint8(e.Value.DataInt))
			case 2:
				val = float64(uint16(e.Value.DataInt))
			case 4:
				val = float64(uint32(e.Value.DataInt))
			case 8:
				val = float64(uint64(e.Value.DataInt))
			}
		}
		r.Value = val * math.Pow10(scaler)
	case gosml.TYPEOCTETSTRING:
		raw := e.Value.DataBytes
		r.EmptyOctets = len(raw) == 0
		clean := bytes.Trim(raw, "\x00 \t\r\n")
		if r.Name == "manufacturer" && len(clean) > 0 && isASCIIString(clean) {
			r.Raw = strings.ToUpper(string(clean))
		} else {
			r.Raw = hex.EncodeToString(raw)
		}
	}
	return r
}

// derivedReadings produces synthetic readings from raw octet-string values
// that carry structured content. Decodes the FNN 10-byte server-ID
// (OBIS 1-0:96.1.0*255) into manufacturer (3-letter ASCII) and serial number.
// Gemäß DIN 43863-5 beginnt eine FNN-Server-ID mit 0x0A (Länge 10) und 0x01 (Sparte Strom).
func derivedReadings(r Reading, e gosml.ListEntry) []Reading {
	if r.Name != "server_id" || len(e.Value.DataBytes) != 10 {
		return nil
	}
	b := e.Value.DataBytes
	if b[0] != 0x0A || b[1] != 0x01 {
		return nil
	}
	// FNN server-ID layout: [prefix 0x0A][medium 0x01][3 ASCII manufacturer][version][4-byte serial BE]
	manufacturer := string(b[2:5])
	for _, c := range manufacturer {
		if c < 'A' || c > 'Z' {
			return nil
		}
	}
	serial := uint32(b[6])<<24 | uint32(b[7])<<16 | uint32(b[8])<<8 | uint32(b[9])
	return []Reading{
		{Name: "manufacturer", OBIS: r.OBIS, Raw: manufacturer},
		{Name: "meter_serial", OBIS: r.OBIS, Raw: fmt.Sprintf("%s-%d", manufacturer, serial)},
	}
}

func isASCIIString(b []byte) bool {
	for _, x := range b {
		if x < 0x20 || x > 0x7E {
			return false
		}
	}
	return true
}

func obisString(o gosml.OctetString) string {
	if len(o) < 6 {
		return fmt.Sprintf("%x", []byte(o))
	}
	return fmt.Sprintf("%d-%d:%d.%d.%d*%d", o[0], o[1], o[2], o[3], o[4], o[5])
}

// DLMS unit codes (subset relevant for electricity meters).
func unitSymbol(u uint8) string {
	switch u {
	case 0x1B:
		return "W"
	case 0x1D:
		return "var"
	case 0x1E:
		return "Wh"
	case 0x1F:
		return "VAh"
	case 0x20:
		return "varh"
	case 0x21:
		return "A"
	case 0x23:
		return "V"
	case 0x2C:
		return "Hz"
	case 0x09:
		return "°C"
	case 0x08:
		return "°"
	case 0x07:
		return "s"
	case 0x06:
		return "min"
	}
	return ""
}

// obisName returns a stable short identifier for common electricity OBIS codes.
// Empty string if the code is not in the known list — callers should fall back
// to the numeric OBIS code as topic suffix.
func obisName(o gosml.OctetString) string {
	if len(o) < 6 {
		return ""
	}
	key := [6]byte{o[0], o[1], o[2], o[3], o[4], o[5]}
	if name, ok := obisNames[key]; ok {
		return name
	}
	return ""
}

var obisNames = map[[6]byte]string{
	{1, 0, 0, 0, 9, 255}:         "device_id",
	{1, 0, 96, 1, 0, 255}:        "server_id",
	{1, 0, 1, 8, 0, 255}:         "energy_import_total",
	{1, 0, 1, 8, 1, 255}:         "energy_import_t1",
	{1, 0, 1, 8, 2, 255}:         "energy_import_t2",
	{1, 0, 2, 8, 0, 255}:         "energy_export_total",
	{1, 0, 2, 8, 1, 255}:         "energy_export_t1",
	{1, 0, 2, 8, 2, 255}:         "energy_export_t2",
	{1, 0, 16, 7, 0, 255}:        "power_total",
	{1, 0, 36, 7, 0, 255}:        "power_l1",
	{1, 0, 56, 7, 0, 255}:        "power_l2",
	{1, 0, 76, 7, 0, 255}:        "power_l3",
	{1, 0, 32, 7, 0, 255}:        "voltage_l1",
	{1, 0, 52, 7, 0, 255}:        "voltage_l2",
	{1, 0, 72, 7, 0, 255}:        "voltage_l3",
	{1, 0, 31, 7, 0, 255}:        "current_l1",
	{1, 0, 51, 7, 0, 255}:        "current_l2",
	{1, 0, 71, 7, 0, 255}:        "current_l3",
	{1, 0, 14, 7, 0, 255}:        "frequency",
	{129, 129, 199, 130, 3, 255}: "manufacturer",
}
