package store

// This file is the events table (T1.3.1): rows written for the event
// sources, each with an encrypted CBOR payload (docs/02-architecture.md
// section 4.2, "Event rows").

import (
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"unicode/utf8"
)

// EventSource is events.source, numbered in the order the schema lists the
// sources.
type EventSource int64

// The event sources.
const (
	SourceFS EventSource = iota
	SourceEditor
	SourceTerminal
	SourceGit
	SourceAgent
	SourceRestore
	SourceSystem
)

// EventData is the plaintext of an events.payload: a CBOR map whose keys
// depend on the source (docs/02-architecture.md section 4.2). A zero field
// is not written, and a key that is not there reads back as zero, except
// ExitCode, which is nil when absent.
type EventData struct {
	// Path is the saved file of an editor event, workspace-relative.
	Path string
	// A terminal command: its id, line, working folder (workspace-relative,
	// "." the root, "" outside or unknown), start and end (0 in the row of
	// its start) and exit code.
	CommandID, Line, Cwd string
	StartMS, EndMS       int64
	ExitCode             *int64
	// A HEAD change that VS Code reported: the repository root
	// (workspace-relative, "." the root, "" above it), the branch and the
	// commit.
	Repo, Branch, Commit string
	// A Git operation found by the Git op detector (T1.3.3): the times of
	// its first and last change and its reflog label. events.ingest never
	// sets them; they are kept for the daemon, which writes none in Phase 1
	// (the timeline writer, T1.3.7, keeps the operations in memory).
	FirstMS, LastMS int64
	Label           string
}

// Event is an events row.
type Event struct {
	ID, Seq  int64 // ID is set by Events, not read by AddEvents
	Source   EventSource
	AtMS     int64
	ActionID int64 // 0 while no action holds the event
	Data     EventData
}

// The CBOR major types of the subset: unsigned and negative integers, text
// strings and maps (RFC 8949 section 3.1).
const (
	cborUint byte = 0
	cborNint byte = 1
	cborText byte = 3
	cborMap  byte = 5
)

// eventField is one key of the payload map: where its value lives in an
// EventData. Exactly one of text, num and opt is set.
type eventField struct {
	key  string
	text func(*EventData) *string
	num  func(*EventData) *int64
	opt  func(*EventData) **int64
}

// eventFields lists the keys in the order they are written, the order of
// the table in docs/02-architecture.md section 4.2.
var eventFields = []eventField{
	{key: "path", text: func(d *EventData) *string { return &d.Path }},
	{key: "id", text: func(d *EventData) *string { return &d.CommandID }},
	{key: "line", text: func(d *EventData) *string { return &d.Line }},
	{key: "cwd", text: func(d *EventData) *string { return &d.Cwd }},
	{key: "start_ms", num: func(d *EventData) *int64 { return &d.StartMS }},
	{key: "end_ms", num: func(d *EventData) *int64 { return &d.EndMS }},
	{key: "exit_code", opt: func(d *EventData) **int64 { return &d.ExitCode }},
	{key: "repo", text: func(d *EventData) *string { return &d.Repo }},
	{key: "branch", text: func(d *EventData) *string { return &d.Branch }},
	{key: "commit", text: func(d *EventData) *string { return &d.Commit }},
	{key: "first_ms", num: func(d *EventData) *int64 { return &d.FirstMS }},
	{key: "last_ms", num: func(d *EventData) *int64 { return &d.LastMS }},
	{key: "label", text: func(d *EventData) *string { return &d.Label }},
}

// cborHead appends the head of a data item: its major type and argument,
// in the shortest form.
func cborHead(b []byte, major byte, n uint64) []byte {
	m := major << 5
	switch {
	case n < 24:
		return append(b, m|byte(n))
	case n <= math.MaxUint8:
		return append(b, m|24, byte(n))
	case n <= math.MaxUint16:
		return binary.BigEndian.AppendUint16(append(b, m|25), uint16(n))
	case n <= math.MaxUint32:
		return binary.BigEndian.AppendUint32(append(b, m|26), uint32(n))
	default:
		return binary.BigEndian.AppendUint64(append(b, m|27), n)
	}
}

func cborInt(b []byte, v int64) []byte {
	if v < 0 {
		return cborHead(b, cborNint, uint64(-(v + 1)))
	}
	return cborHead(b, cborUint, uint64(v))
}

func cborString(b []byte, s string) []byte {
	return append(cborHead(b, cborText, uint64(len(s))), s...)
}

// encodeEventData returns the CBOR map of d: its non-zero fields, and
// ExitCode when it is set, as text keys in the order of eventFields.
func encodeEventData(d EventData) []byte {
	type pair struct {
		key   string
		text  string
		num   int64
		isNum bool
	}
	var pairs []pair
	for _, f := range eventFields {
		switch {
		case f.text != nil:
			if v := *f.text(&d); v != "" {
				pairs = append(pairs, pair{key: f.key, text: v})
			}
		case f.num != nil:
			if v := *f.num(&d); v != 0 {
				pairs = append(pairs, pair{key: f.key, num: v, isNum: true})
			}
		default:
			if v := *f.opt(&d); v != nil {
				pairs = append(pairs, pair{key: f.key, num: *v, isNum: true})
			}
		}
	}
	b := cborHead(nil, cborMap, uint64(len(pairs)))
	for _, p := range pairs {
		b = cborString(b, p.key)
		if p.isNum {
			b = cborInt(b, p.num)
		} else {
			b = cborString(b, p.text)
		}
	}
	return b
}

// cborReader reads the subset back. Every error matches
// ErrPayloadMalformed.
type cborReader struct {
	b []byte
}

func malformed(format string, args ...any) error {
	return fmt.Errorf("%w: event data: %s", ErrPayloadMalformed, fmt.Sprintf(format, args...))
}

// head reads a head with a definite argument: no indefinite length, no
// reserved value, and no simple value or float (major type 7).
func (r *cborReader) head() (major byte, n uint64, err error) {
	if len(r.b) == 0 {
		return 0, 0, malformed("truncated")
	}
	major, info := r.b[0]>>5, r.b[0]&0x1f
	r.b = r.b[1:]
	if major == 7 {
		return 0, 0, malformed("major type 7 (simple value or float)")
	}
	if info < 24 {
		return major, uint64(info), nil
	}
	if info > 27 {
		return 0, 0, malformed("indefinite or reserved length")
	}
	size := 1 << (info - 24)
	if len(r.b) < size {
		return 0, 0, malformed("truncated")
	}
	for _, c := range r.b[:size] {
		n = n<<8 | uint64(c)
	}
	r.b = r.b[size:]
	return major, n, nil
}

func (r *cborReader) text(n uint64) (string, error) {
	if n > uint64(len(r.b)) {
		return "", malformed("truncated")
	}
	s := string(r.b[:n])
	r.b = r.b[n:]
	if !utf8.ValidString(s) {
		return "", malformed("text is not UTF-8")
	}
	return s, nil
}

// decodeEventData reads a CBOR map that encodeEventData wrote. The keys may
// come in any order and a key it does not know is skipped, but every value
// must be a text string or an integer, and a key may appear once.
func decodeEventData(b []byte) (EventData, error) {
	var d EventData
	r := cborReader{b: b}
	major, n, err := r.head()
	if err != nil {
		return d, err
	}
	if major != cborMap {
		return d, malformed("not a map")
	}
	seen := map[string]bool{}
	for range n {
		major, kn, err := r.head()
		if err != nil {
			return d, err
		}
		if major != cborText {
			return d, malformed("a key is not a text string")
		}
		key, err := r.text(kn)
		if err != nil {
			return d, err
		}
		if seen[key] {
			return d, malformed("key %q twice", key)
		}
		seen[key] = true
		major, vn, err := r.head()
		if err != nil {
			return d, err
		}
		var text string
		var num int64
		switch major {
		case cborText:
			if text, err = r.text(vn); err != nil {
				return d, err
			}
		case cborUint, cborNint:
			if vn > math.MaxInt64 {
				return d, malformed("integer of key %q out of range", key)
			}
			num = int64(vn)
			if major == cborNint {
				num = -1 - num
			}
		default:
			return d, malformed("value of key %q is of major type %d", key, major)
		}
		i := slices.IndexFunc(eventFields, func(f eventField) bool { return f.key == key })
		if i < 0 {
			continue // a key of a later version
		}
		f := eventFields[i]
		if (f.text != nil) != (major == cborText) {
			return d, malformed("value of key %q has the wrong type", key)
		}
		switch {
		case f.text != nil:
			*f.text(&d) = text
		case f.num != nil:
			*f.num(&d) = num
		default:
			*f.opt(&d) = &num
		}
	}
	if len(r.b) != 0 {
		return d, malformed("%d bytes after the map", len(r.b))
	}
	return d, nil
}

// AddEvents inserts the events in one transaction, each payload sealed
// with c for its row. Their ID and ActionID are not read.
func (m *Meta) AddEvents(ctx context.Context, c *PayloadCipher, events []Event) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store events: %w", err)
	}
	defer tx.Rollback()
	insert, err := tx.PrepareContext(ctx, `INSERT INTO events(seq, source, at_ms, payload) VALUES (?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("store events: %w", err)
	}
	for _, e := range events {
		row := EventRow{Seq: e.Seq, Source: int64(e.Source), AtMS: e.AtMS}
		if _, err := insert.ExecContext(ctx, e.Seq, int64(e.Source), e.AtMS, c.Seal(row, encodeEventData(e.Data))); err != nil {
			return fmt.Errorf("store events: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store events: %w", err)
	}
	return nil
}

// Events returns at most limit events with an id above afterID, by id,
// with their payloads opened with c. A payload that does not open fails
// the call with an error that names its row and matches ErrPayloadAuth or
// ErrPayloadMalformed.
func (m *Meta) Events(ctx context.Context, c *PayloadCipher, afterID int64, limit int) ([]Event, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT id, seq, source, at_ms, coalesce(action_id, 0), payload
		FROM events WHERE id > ? ORDER BY id LIMIT ?`, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var payload []byte
		if err := rows.Scan(&e.ID, &e.Seq, &e.Source, &e.AtMS, &e.ActionID, &payload); err != nil {
			return nil, fmt.Errorf("read events: %w", err)
		}
		plain, err := c.Open(EventRow{Seq: e.Seq, Source: int64(e.Source), AtMS: e.AtMS}, payload)
		if err == nil {
			e.Data, err = decodeEventData(plain)
		}
		if err != nil {
			return nil, fmt.Errorf("read event %d: %w", e.ID, err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	return out, nil
}
