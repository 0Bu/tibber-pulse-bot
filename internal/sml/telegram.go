package sml

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	gosml "github.com/andig/gosml"
)

var (
	escape             = []byte{0x1b, 0x1b, 0x1b, 0x1b}
	start              = []byte{0x1b, 0x1b, 0x1b, 0x1b, 1, 1, 1, 1}
	errMessageChecksum = errors.New("SML message checksum mismatch")
)

// ParseTelegrams keeps the readings from each complete transport frame together.
// Bridge captures may start or end partway through a frame. A bad frame does
// not discard complete frames before or after it.
func ParseTelegrams(payload []byte) ([][]Reading, error) {
	var telegrams [][]Reading
	var pending []Reading
	var firstErr error
	for {
		i := bytes.Index(payload, start)
		if i < 0 {
			break
		}
		body, rest, err := transportBody(payload[i:])
		payload = rest
		overlap := err == errOverlappingFooter
		var readings []Reading
		var recovered bool
		if err == nil || overlap {
			readings, recovered, err = fileReadings(body)
		}
		// If the overlapping successor fails, keep the CRC-confirmed frame.
		// Readings recovered from a later start are independent of that frame.
		if len(pending) > 0 && (len(readings) == 0 || recovered) {
			telegrams = append(telegrams, pending)
		}
		pending = nil
		if overlap {
			pending = readings
		} else if len(readings) > 0 {
			telegrams = append(telegrams, readings)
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

var errOverlappingFooter = errors.New("SML checksum overlaps next start")

// transportBody consumes one escaped file and its footer. Some meters use a
// different transport CRC. Individual message CRCs are checked in fileReadings.
func transportBody(wire []byte) (body, remaining []byte, err error) {
	data := wire[len(start):] // caller matched the full start sequence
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
			return finishTransportBody(wire, body, suffix)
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

func finishTransportBody(wire, body, suffix []byte) ([]byte, []byte, error) {
	if len(suffix) < 8 || len(wire) < len(suffix) {
		return nil, nil, io.ErrUnexpectedEOF
	}
	// A short footer can borrow the next start's bytes for its pad
	// count or checksum. Leave that whole start for the next scan.
	marker, rest := suffix[:8], suffix[8:]
	pad := int(marker[5])
	validPad := pad <= 3 && pad <= len(body)
	crcEnd := len(wire) - len(suffix) + 6
	validChecksum := func() bool {
		return gosml.Crc16Calculate(wire[:crcEnd], crcEnd) == binary.BigEndian.Uint16(marker[6:])
	}
	// Some DZG meters pad an already aligned file with a full block.
	if pad == 4 && len(body)%4 == 0 && bytes.HasSuffix(body, []byte{0, 0, 0, 0}) {
		validPad = validChecksum()
	}
	for offset := 5; offset < len(marker); offset++ {
		if bytes.HasPrefix(suffix[offset:], start) {
			if validPad && validChecksum() {
				return body[:len(body)-pad], suffix[offset:], errOverlappingFooter
			}
			return nil, suffix[offset:], io.ErrUnexpectedEOF
		}
	}
	if !validPad {
		return nil, rest, errors.New("invalid SML frame padding")
	}
	return body[:len(body)-pad], rest, nil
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
	data          []byte
	fieldsLeft    int
	literalOctets []octetRange
	inTrailer     bool
}

// Offsets are measured from the end of the file, including when recovery
// resumes partway through it.
type octetRange struct {
	length    int
	remaining int
}

func (d *decoder) readHeader() (kind byte, length, headerSize int, err error) {
	if len(d.data) == 0 {
		return 0, 0, 0, io.ErrUnexpectedEOF
	}
	kind = d.data[0] & gosml.TYPEFIELD
	for {
		if headerSize == len(d.data) {
			return 0, 0, 0, io.ErrUnexpectedEOF
		}
		b := d.data[headerSize]
		if headerSize > 0 && b&gosml.TYPEFIELD != 0 {
			return 0, 0, 0, errors.New("invalid continuation in SML length")
		}
		// Even a list needs at least one wire byte per child.
		if length > len(d.data)/16 {
			return 0, 0, 0, errors.New("SML length exceeds remaining input")
		}
		length = length*16 + int(b&15)
		headerSize++
		if b&0x80 == 0 {
			d.data = d.data[headerSize:]
			return kind, length, headerSize, nil
		}
	}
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

	kind, length, headerSize, err := d.readHeader()
	if err != nil {
		return field{}, err
	}
	v := field{kind: kind}
	if kind != gosml.TYPELIST {
		size := length - headerSize
		if size < 0 || size > len(d.data) {
			return field{}, errors.New("invalid SML field size")
		}
		v.data, d.data = d.data[:size], d.data[size:]
		if !d.inTrailer && kind == gosml.TYPEOCTETSTRING && bytes.Contains(v.data, start) {
			d.literalOctets = append(d.literalOctets, octetRange{size, len(d.data)})
		}
		return v, nil
	}
	if length > len(d.data) {
		return field{}, io.ErrUnexpectedEOF
	}
	for i := range length {
		// A checksum or end marker misread as octets can consume bytes
		// from the next file. Neither trailer field can contain payload.
		if depth == 0 && length == 6 && i == 4 {
			d.inTrailer = true
		}
		child, err := d.field(depth + 1)
		if err != nil {
			return field{}, err
		}
		v.children = append(v.children, child)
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

type recoveryFallback struct {
	readings  []Reading
	recovered bool
	err       error
}

// fileReadings also reports whether it found the readings at a later frame start.
func fileReadings(body []byte) ([]Reading, bool, error) {
	var recovered bool
	d := decoder{data: body}
	var readings []Reading
	// Only scanning forward for a marker is not enough: a malformed message
	// can consume bytes beyond it before failing. Limit such repeated decoding
	// to one extra pass over the size of the file.
	replayBudget := len(body)
	var fallback recoveryFallback
	for len(d.data) > 0 {
		wire := d.data
		entries, err := d.messageReadings(wire)
		if err == nil {
			// A CRC-checked OpenResponse confirms the recovered start even
			// without readings. Padding alone cannot confirm a new file.
			if recovered && wire[0] != 0 {
				fallback = recoveryFallback{}
			}
			readings = append(readings, entries...)
			continue
		}

		if err == errMessageChecksum {
			// The message trailer was decoded in full. A start immediately
			// after it and the optional padding belongs to the next file.
			rest := d.data
			for pad := 0; pad < 4 && len(rest) > 0 && rest[0] == 0; pad++ {
				rest = rest[1:]
			}
			if bytes.HasPrefix(rest, start) {
				wire = rest
			}
		}

		// Four surviving footer escapes followed by a new start look like
		// escaped data on the wire. Look inside a failed message, but never
		// split a valid message at a start sequence in an octet string.
		next := d.recoveryStart(wire)
		if next == 0 {
			// At a message boundary this is an actual start. The preceding
			// frame was incomplete even if the following one also fails.
			fallback = recoveryFallback{err: io.ErrUnexpectedEOF}
		} else if len(readings) > 0 || fallback.err == nil {
			// A later frame can contain good readings before a damaged
			// closing message. Keep their origin for overlap resolution.
			fallback = recoveryFallback{readings: readings, recovered: recovered, err: err}
		}
		if next < 0 {
			return fallback.readings, fallback.recovered, fallback.err
		}
		restart := wire[next+len(start):]
		replayBudget -= max(0, len(restart)-len(d.data))
		if replayBudget < 0 {
			return fallback.readings, fallback.recovered, fallback.err
		}
		readings = nil
		d.data = restart
		recovered = true
	}
	return readings, recovered, nil
}

func (d *decoder) recoveryStart(wire []byte) int {
	next := bytes.Index(wire, start)
	for _, field := range d.literalOctets {
		end := len(wire) - field.remaining
		if next < 0 || next < end-field.length {
			break
		}
		if next+len(start) <= end {
			// A later bad trailer doesn't turn a complete octet value into
			// framing. A start crossing the end of that field is still possible.
			resume := end - len(start) + 1
			next = bytes.Index(wire[resume:], start)
			if next >= 0 {
				next += resume
			}
		}
	}
	return next
}

func (d *decoder) messageReadings(wire []byte) ([]Reading, error) {
	d.fieldsLeft = maxMessageFields
	d.literalOctets = d.literalOctets[:0]
	d.inTrailer = false
	msg, err := d.field(0)
	if err != nil {
		return nil, err
	}
	if msg.kind == endOfMessage {
		return nil, nil
	}
	if msg.kind != gosml.TYPELIST || len(msg.children) != 6 {
		return nil, errors.New("invalid SML message")
	}
	crc := msg.children[4]
	end := len(wire) - len(d.data)
	// A leading zero in the 16-bit checksum can be omitted on the wire.
	crcStart := end - len(crc.data) - 2
	if crcStart < 0 || crc.kind != gosml.TYPEUNSIGNED || len(crc.data) < 1 || len(crc.data) > 2 || msg.children[5].kind != endOfMessage || wire[crcStart] != 0x61+byte(len(crc.data)) {
		return nil, errors.New("invalid SML message trailer")
	}
	checksum, _ := crc.integer()
	if gosml.Crc16Calculate(wire[:crcStart], crcStart) != uint16(checksum) {
		return nil, errMessageChecksum
	}
	messageBody := msg.children[3]
	if messageBody.kind != gosml.TYPELIST || len(messageBody.children) != 2 {
		return nil, errors.New("invalid SML message body")
	}
	tag, err := messageBody.children[0].integer()
	if err != nil {
		return nil, err
	}
	if tag == gosml.MESSAGEGETLISTRESPONSE {
		return responseReadings(messageBody.children[1])
	}
	return nil, nil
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
		if e.Value.Typ == gosml.TYPELIST {
			// A structured value such as SML_Time has no scalar Reading.
			continue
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
	case gosml.TYPELIST:
		// SML_ListType is a CHOICE. Its fields were decoded before the
		// message CRC was checked, so its extent is known.
		if len(value.children) != 2 || value.children[1].kind == endOfMessage {
			return e, errors.New("invalid SML list value")
		}
		tag := value.children[0]
		if tag.kind != gosml.TYPEUNSIGNED || len(tag.data) != 1 {
			return e, errors.New("invalid SML list value tag")
		}
	default:
		return e, errors.New("unsupported SML value type")
	}
	return e, nil
}
