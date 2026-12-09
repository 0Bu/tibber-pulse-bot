package sml

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	gosml "github.com/andig/gosml"
)

var (
	escape = []byte{0x1b, 0x1b, 0x1b, 0x1b}
	start  = []byte{0x1b, 0x1b, 0x1b, 0x1b, 1, 1, 1, 1}
)

// ParseTelegrams keeps the readings from each complete transport frame together.
// Bridge captures may start or end partway through a frame. A bad frame does
// not discard complete frames before or after it.
func ParseTelegrams(payload []byte) ([][]Reading, error) {
	var telegrams [][]Reading
	var firstErr error
	for {
		i := bytes.Index(payload, start)
		if i < 0 {
			break
		}
		var body []byte
		var err error
		body, payload, err = transportBody(payload[i+len(start):])
		if err == nil {
			var readings []Reading
			readings, err = fileReadings(body)
			if len(readings) > 0 {
				telegrams = append(telegrams, readings)
			}
		}
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if len(telegrams) > 0 {
		return telegrams, nil
	}
	return nil, firstErr
}

// transportBody consumes one escaped file and its footer. Some meters use a
// different transport CRC. Individual message CRCs are checked in fileReadings.
func transportBody(data []byte) (body, remaining []byte, err error) {
	for {
		i := bytes.Index(data, escape)
		if i < 0 || len(data)-i < 8 {
			return nil, nil, io.ErrUnexpectedEOF
		}
		body = append(body, data[:i]...)
		suffix := data[i:]
		marker := suffix[:8]
		data = data[i+8:]
		switch {
		case marker[4] == 0x1a:
			pad := int(marker[5])
			if pad > 3 || pad > len(body) {
				return nil, data, errors.New("invalid SML frame padding")
			}
			return body[:len(body)-pad], data, nil
		case bytes.Equal(marker[4:], escape):
			body = append(body, escape...)
		case bytes.Equal(marker, start):
			// A new telegram began before the previous footer.
			return nil, suffix, io.ErrUnexpectedEOF
		default:
			// Look for a new frame even when its start overlaps this escape.
			return nil, suffix[1:], errors.New("unrecognized SML transport escape")
		}
	}
}

// A field refers to its wire data. List lengths count children, while other
// lengths count the complete field, including its type/length header.
type field struct {
	kind     byte
	data     []byte
	children []field
}

const endOfMessage byte = 0xff

// Bound the decoded representation independently of the transport payload size.
const maxMessageFields = 16 * 1024

type decoder struct {
	data       []byte
	fieldsLeft int
}

func (d *decoder) field(depth int) (field, error) {
	if d.fieldsLeft == 0 {
		return field{}, errors.New("SML message field limit exceeded")
	}
	d.fieldsLeft--
	if depth > 32 {
		return field{}, errors.New("SML list nesting limit exceeded")
	}
	if len(d.data) == 0 {
		return field{}, io.ErrUnexpectedEOF
	}
	if d.data[0] == 0 {
		d.data = d.data[1:]
		return field{kind: endOfMessage}, nil
	}

	kind := d.data[0] & gosml.TYPEFIELD
	length := 0
	headerSize := 0
	for {
		if headerSize == len(d.data) {
			return field{}, io.ErrUnexpectedEOF
		}
		b := d.data[headerSize]
		if headerSize > 0 && b&gosml.TYPEFIELD != 0 {
			return field{}, errors.New("invalid continuation in SML length")
		}
		// Even a list needs at least one wire byte per child.
		if length > len(d.data)/16 {
			return field{}, errors.New("SML length exceeds remaining input")
		}
		length = length*16 + int(b&15)
		headerSize++
		if b&0x80 == 0 {
			break
		}
	}
	d.data = d.data[headerSize:]
	v := field{kind: kind}
	if kind == gosml.TYPELIST {
		if length > len(d.data) {
			return field{}, io.ErrUnexpectedEOF
		}
		for range length {
			child, err := d.field(depth + 1)
			if err != nil {
				return field{}, err
			}
			v.children = append(v.children, child)
		}
	} else {
		size := length - headerSize
		if size < 0 || size > len(d.data) {
			return field{}, errors.New("invalid SML field size")
		}
		v.data, d.data = d.data[:size], d.data[size:]
	}
	return v, nil
}

func (f field) integer() (int64, error) {
	if (f.kind != gosml.TYPEINTEGER && f.kind != gosml.TYPEUNSIGNED) || len(f.data) == 0 || len(f.data) > 8 {
		return 0, errors.New("invalid SML integer")
	}
	// Extend the sign from the encoded width, including 24- and 48-bit values.
	var n int64
	if f.kind == gosml.TYPEINTEGER && f.data[0]&0x80 != 0 {
		n = -1
	}
	for _, b := range f.data {
		n = n<<8 | int64(b)
	}
	return n, nil
}

func fileReadings(body []byte) ([]Reading, error) {
	d := decoder{data: body}
	var readings []Reading
	for len(d.data) > 0 {
		wire := d.data
		d.fieldsLeft = maxMessageFields
		msg, err := d.field(0)
		if err != nil {
			return readings, err
		}
		if msg.kind == endOfMessage {
			continue
		}
		if msg.kind != gosml.TYPELIST || len(msg.children) != 6 {
			return readings, errors.New("invalid SML message")
		}
		crc := msg.children[4]
		end := len(wire) - len(d.data)
		// A leading zero in the 16-bit checksum can be omitted on the wire.
		crcStart := end - len(crc.data) - 2
		if crcStart < 0 || crc.kind != gosml.TYPEUNSIGNED || len(crc.data) < 1 || len(crc.data) > 2 || msg.children[5].kind != endOfMessage || wire[crcStart] != 0x61+byte(len(crc.data)) {
			return readings, errors.New("invalid SML message trailer")
		}
		checksum, _ := crc.integer()
		if gosml.Crc16Calculate(wire[:crcStart], crcStart) != uint16(checksum) {
			return readings, errors.New("SML message checksum mismatch")
		}
		messageBody := msg.children[3]
		if messageBody.kind != gosml.TYPELIST || len(messageBody.children) != 2 {
			return readings, errors.New("invalid SML message body")
		}
		tag, err := messageBody.children[0].integer()
		if err != nil {
			return readings, err
		}
		if tag == gosml.MESSAGEGETLISTRESPONSE {
			entries, err := responseReadings(messageBody.children[1])
			if err != nil {
				return readings, err
			}
			readings = append(readings, entries...)
		}
	}
	return readings, nil
}

func responseReadings(response field) ([]Reading, error) {
	if response.kind != gosml.TYPELIST || len(response.children) != 7 || response.children[4].kind != gosml.TYPELIST {
		return nil, errors.New("invalid SML GetListResponse")
	}
	var out []Reading
	hasServerID := false
	var deviceID []byte
	for _, item := range response.children[4].children {
		e, err := listEntry(item)
		if err != nil {
			return nil, err
		}
		r := entryToReading(e)
		switch r.Name {
		case "server_id":
			hasServerID = hasServerID || r.Raw != ""
		case "device_id":
			deviceID = e.Value.DataBytes
		}
		out = append(out, r)
		out = append(out, derivedReadings(r, e)...)
	}
	id := response.children[1]
	if len(out) > 0 && !hasServerID && id.kind == gosml.TYPEOCTETSTRING && len(id.data) > 0 {
		// If the device ID repeats the response's server ID, both identify
		// this meter. Preserve its established raw discovery identifier.
		if len(deviceID) == 0 || bytes.Equal(deviceID, id.data) {
			r := Reading{Name: "server_id", Raw: fmt.Sprintf("%x", id.data)}
			out = append(out, r)
			if len(deviceID) == 0 {
				out = append(out, derivedReadings(r, gosml.ListEntry{Value: gosml.Value{DataBytes: id.data}})...)
			}
		}
	}
	return out, nil
}

func listEntry(item field) (gosml.ListEntry, error) {
	var e gosml.ListEntry
	if item.kind != gosml.TYPELIST || len(item.children) != 7 || item.children[0].kind != gosml.TYPEOCTETSTRING {
		return e, errors.New("invalid SML list entry")
	}
	e.ObjName = item.children[0].data
	unit, scaler := item.children[3], item.children[4]
	if unit.kind == gosml.TYPEUNSIGNED && len(unit.data) == 1 {
		e.Unit = unit.data[0]
	}
	if scaler.kind == gosml.TYPEINTEGER && len(scaler.data) == 1 {
		e.Scaler = int8(scaler.data[0])
	}
	value := item.children[5]
	e.Value.Typ = value.kind
	switch value.kind {
	case gosml.TYPEINTEGER, gosml.TYPEUNSIGNED:
		n, err := value.integer()
		if err != nil {
			return e, err
		}
		e.Value.DataInt = n
		e.Value.Typ |= byte(len(value.data))
	case gosml.TYPEOCTETSTRING:
		e.Value.DataBytes = value.data
	case gosml.TYPEBOOLEAN:
		if len(value.data) != 1 {
			return e, errors.New("invalid SML boolean")
		}
		e.Value.DataBoolean = value.data[0] != 0
	default:
		return e, errors.New("unsupported SML value type")
	}
	return e, nil
}
