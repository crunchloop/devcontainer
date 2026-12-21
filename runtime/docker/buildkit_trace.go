package docker

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/crunchloop/devcontainer/runtime"
)

// Bounds on the partial-line buffers kept by buildkitTraceDecoder.
const (
	// maxLogLineBytes caps one emitted log line. A line that grows past
	// it, with no newline yet, is emitted in pieces of at most this
	// size.
	maxLogLineBytes = 16 << 10

	// maxOpenLineBuffers caps how many (vertex, stream) pairs may hold
	// an unterminated line at once. Opening one more flushes the least
	// recently written buffer first, so memory stays bounded at about
	// maxOpenLineBuffers * maxLogLineBytes however many vertices a
	// build has.
	maxOpenLineBuffers = 64
)

// buildkitStreamStderr is the VertexLog stream number of stderr
// (stdout is 1).
const buildkitStreamStderr = 2

// buildkitTraceDecoder decodes the `moby.buildkit.trace` aux records
// dockerd emits when building under BuildKit. The aux payload is a
// base64-encoded `controlapi.StatusResponse` protobuf:
//
//	message StatusResponse {
//	  repeated Vertex      vertexes = 1;
//	  repeated VertexStatus statuses = 2;
//	  repeated VertexLog   logs     = 3;
//	}
//	message Vertex {
//	  string digest = 1; repeated string inputs = 2; string name = 3;
//	  bool cached = 4; Timestamp started = 5; Timestamp completed = 6;
//	  string error = 7; ...
//	}
//	message VertexLog {
//	  string vertex = 1; Timestamp timestamp = 2; int64 stream = 3;
//	  bytes msg = 4;
//	}
//
// We parse the wire format directly via protowire — buildkit's own Go
// types live in github.com/moby/buildkit, which would pull ~250
// transitive modules (containerd, k8s, sigstore, AWS/Azure SDKs). The
// fields we care about (name, cached, started, completed, error, log
// vertex, stream and msg) are stable and a hand-roll is small.
//
// State is tracked across StatusResponse updates: BuildKit re-sends the
// same vertex digest with incremental field updates. We dedupe by
// emitting a BuildEventLayer only on start- and complete-transitions
// per digest.
//
// VertexLog records carry output in chunks that may end mid-line. The
// decoder keeps the unterminated tail per (vertex, stream) and emits
// only whole lines, each tagged with its vertex, the vertex's name and
// its stream. Carriage-return redraws within a line are folded to the
// line's final state (see progress.go). A tail is flushed as a line
// when its vertex completes, when it grows past maxLogLineBytes, when
// its buffer is evicted (see maxOpenLineBuffers), and at the end of the
// build (flush).
type buildkitTraceDecoder struct {
	vertices map[string]*vertexState
	partial  map[lineKey]*lineBuf
	seq      uint64 // write counter, orders partial buffers by recency
}

// vertexState is what the decoder remembers about one vertex digest.
type vertexState struct {
	name      string
	started   bool
	completed bool
}

// lineKey identifies one partial-line buffer.
type lineKey struct {
	vertex string
	stream int64
}

// lineBuf is an unterminated line and the time (in decoder writes) it
// was last appended to.
type lineBuf struct {
	data []byte
	seq  uint64
}

// vertexUpdate is one decoded Vertex record.
type vertexUpdate struct {
	digest, name, err         string
	cached, started, complete bool
}

// vertexLogRecord is one decoded VertexLog record.
type vertexLogRecord struct {
	vertex string
	stream int64
	msg    []byte
}

func newBuildkitTraceDecoder() *buildkitTraceDecoder {
	return &buildkitTraceDecoder{
		vertices: map[string]*vertexState{},
		partial:  map[lineKey]*lineBuf{},
	}
}

// handleAux base64-decodes and parses a moby.buildkit.trace aux
// payload. Best-effort: malformed records are silently ignored — the
// build's authoritative success/failure is reported via the outer
// JSON-line stream's `error`/`errorDetail` fields, not via aux.
func (d *buildkitTraceDecoder) handleAux(aux json.RawMessage, out *buildEventSender) {
	var b64 string
	if err := json.Unmarshal(aux, &b64); err != nil {
		return
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return
	}
	d.decodeStatus(raw, out)
}

// decodeStatus parses one StatusResponse and emits its events in this
// order: start transitions, log lines, complete transitions. A single
// response may carry a vertex's start, its output and its completion;
// this order keeps the output between the two layer events, and lets a
// completion flush the vertex's last unterminated line before its DONE
// event.
func (d *buildkitTraceDecoder) decodeStatus(buf []byte, out *buildEventSender) {
	var (
		vertexes []vertexUpdate
		logs     []vertexLogRecord
	)
	// Parse what is well-formed; stop at the first malformed field and
	// still act on the records parsed before it.
parse:
	for len(buf) > 0 {
		num, typ, n := protowire.ConsumeTag(buf)
		if n < 0 {
			break
		}
		buf = buf[n:]
		switch {
		case num == 1 && typ == protowire.BytesType: // Vertex
			v, m := protowire.ConsumeBytes(buf)
			if m < 0 {
				break parse
			}
			if u, ok := decodeVertex(v); ok {
				vertexes = append(vertexes, u)
			}
			buf = buf[m:]
		case num == 3 && typ == protowire.BytesType: // VertexLog
			v, m := protowire.ConsumeBytes(buf)
			if m < 0 {
				break parse
			}
			if l, ok := decodeLog(v); ok {
				logs = append(logs, l)
			}
			buf = buf[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, buf)
			if m < 0 {
				break parse
			}
			buf = buf[m:]
		}
	}

	for _, u := range vertexes {
		st := d.vertex(u.digest)
		st.name = u.name
		if u.started && !st.started {
			st.started = true
			d.emit(out, runtime.BuildEvent{
				Kind:       runtime.BuildEventLayer,
				Message:    fmt.Sprintf("START %s", u.name),
				LayerID:    u.digest,
				Vertex:     u.digest,
				VertexName: u.name,
			})
		}
	}
	for _, l := range logs {
		d.handleLog(l, out)
	}
	for _, u := range vertexes {
		st := d.vertex(u.digest)
		if !u.complete || st.completed {
			continue
		}
		st.completed = true
		d.flushVertex(u.digest, out)
		status := "DONE"
		switch {
		case u.err != "":
			status = "ERROR: " + u.err
		case u.cached:
			status = "CACHED"
		}
		d.emit(out, runtime.BuildEvent{
			Kind:       runtime.BuildEventLayer,
			Message:    fmt.Sprintf("%s %s", status, u.name),
			LayerID:    u.digest,
			Vertex:     u.digest,
			VertexName: u.name,
		})
	}
}

// vertex returns the state for digest, creating it if needed.
func (d *buildkitTraceDecoder) vertex(digest string) *vertexState {
	st := d.vertices[digest]
	if st == nil {
		st = &vertexState{}
		d.vertices[digest] = st
	}
	return st
}

// decodeVertex parses a Vertex record. ok is false when the record is
// malformed or lacks a digest or name.
func decodeVertex(buf []byte) (u vertexUpdate, ok bool) {
	for len(buf) > 0 {
		num, typ, n := protowire.ConsumeTag(buf)
		if n < 0 {
			return u, false
		}
		buf = buf[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			s, m := protowire.ConsumeBytes(buf)
			if m < 0 {
				return u, false
			}
			u.digest = string(s)
			buf = buf[m:]
		case num == 3 && typ == protowire.BytesType:
			s, m := protowire.ConsumeBytes(buf)
			if m < 0 {
				return u, false
			}
			u.name = string(s)
			buf = buf[m:]
		case num == 4 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(buf)
			if m < 0 {
				return u, false
			}
			u.cached = v != 0
			buf = buf[m:]
		case num == 5 && typ == protowire.BytesType:
			_, m := protowire.ConsumeBytes(buf)
			if m < 0 {
				return u, false
			}
			u.started = true
			buf = buf[m:]
		case num == 6 && typ == protowire.BytesType:
			_, m := protowire.ConsumeBytes(buf)
			if m < 0 {
				return u, false
			}
			u.complete = true
			buf = buf[m:]
		case num == 7 && typ == protowire.BytesType:
			s, m := protowire.ConsumeBytes(buf)
			if m < 0 {
				return u, false
			}
			u.err = string(s)
			buf = buf[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, buf)
			if m < 0 {
				return u, false
			}
			buf = buf[m:]
		}
	}
	return u, u.digest != "" && u.name != ""
}

// decodeLog parses a VertexLog record. ok is false when the record is
// malformed or carries no output.
func decodeLog(buf []byte) (l vertexLogRecord, ok bool) {
	for len(buf) > 0 {
		num, typ, n := protowire.ConsumeTag(buf)
		if n < 0 {
			return l, false
		}
		buf = buf[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			s, m := protowire.ConsumeBytes(buf)
			if m < 0 {
				return l, false
			}
			l.vertex = string(s)
			buf = buf[m:]
		case num == 3 && typ == protowire.VarintType:
			v, m := protowire.ConsumeVarint(buf)
			if m < 0 {
				return l, false
			}
			l.stream = int64(v)
			buf = buf[m:]
		case num == 4 && typ == protowire.BytesType:
			s, m := protowire.ConsumeBytes(buf)
			if m < 0 {
				return l, false
			}
			l.msg = s
			buf = buf[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, buf)
			if m < 0 {
				return l, false
			}
			buf = buf[m:]
		}
	}
	return l, len(l.msg) > 0
}

// handleLog appends a VertexLog chunk to its (vertex, stream) buffer,
// emits every whole line, and keeps the unterminated tail, compacted
// to the redraws it can still need (compactRedraws). The tail is
// emitted at once if the vertex has already completed: no completion
// will come to flush it. Such late output is therefore folded only
// within each chunk.
func (d *buildkitTraceDecoder) handleLog(l vertexLogRecord, out *buildEventSender) {
	key := lineKey{vertex: l.vertex, stream: l.stream}
	data := l.msg
	if b := d.partial[key]; b != nil {
		data = append(b.data, data...)
		delete(d.partial, key)
	}
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		d.emitLine(key, data[:i], out)
		data = data[i+1:]
	}
	data = compactRedraws(data)
	for len(data) > maxLogLineBytes {
		cut := lineCut(data, maxLogLineBytes)
		d.emitLine(key, data[:cut], out)
		data = data[cut:]
	}
	if len(data) == 0 {
		return
	}
	if st := d.vertices[l.vertex]; st != nil && st.completed {
		d.emitLine(key, data, out)
		return
	}
	if len(d.partial) >= maxOpenLineBuffers {
		d.evictOldest(out)
	}
	d.seq++
	d.partial[key] = &lineBuf{data: bytes.Clone(data), seq: d.seq}
}

// evictOldest flushes the least recently written partial buffer.
func (d *buildkitTraceDecoder) evictOldest(out *buildEventSender) {
	var (
		oldest lineKey
		found  bool
		minSeq uint64
	)
	for k, b := range d.partial {
		if !found || b.seq < minSeq {
			oldest, minSeq, found = k, b.seq, true
		}
	}
	if found {
		d.flushKey(oldest, out)
	}
}

// flushVertex emits the unterminated lines of one vertex, stdout
// before stderr.
func (d *buildkitTraceDecoder) flushVertex(digest string, out *buildEventSender) {
	var keys []lineKey
	for k := range d.partial {
		if k.vertex == digest {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].stream < keys[j].stream })
	for _, k := range keys {
		d.flushKey(k, out)
	}
}

// flush emits every unterminated line, oldest buffer first. Call it at
// the end of the build.
func (d *buildkitTraceDecoder) flush(out *buildEventSender) {
	keys := make([]lineKey, 0, len(d.partial))
	for k := range d.partial {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return d.partial[keys[i]].seq < d.partial[keys[j]].seq })
	for _, k := range keys {
		d.flushKey(k, out)
	}
}

func (d *buildkitTraceDecoder) flushKey(k lineKey, out *buildEventSender) {
	b := d.partial[k]
	if b == nil {
		return
	}
	delete(d.partial, k)
	d.emitLine(k, b.data, out)
}

// emitLine emits one line of a vertex's output, folded to its final
// state (foldRedraws). Empty lines are dropped, as they always were. A
// line is at most maxLogLineBytes here: handleLog splits longer tails,
// and a complete line longer than that is split too.
func (d *buildkitTraceDecoder) emitLine(k lineKey, line []byte, out *buildEventSender) {
	line = foldRedraws(line)
	for len(line) > maxLogLineBytes {
		cut := lineCut(line, maxLogLineBytes)
		d.emitLine(k, line[:cut], out)
		line = line[cut:]
	}
	if len(line) == 0 {
		return
	}
	var name string
	if st := d.vertices[k.vertex]; st != nil {
		name = st.name
	}
	msg := string(line)
	d.emit(out, runtime.BuildEvent{
		Kind:       runtime.BuildEventLog,
		Message:    msg,
		Progress:   isProgressLine(msg),
		Stream:     streamName(k.stream),
		Vertex:     k.vertex,
		VertexName: name,
	})
}

// emit is the decoder's single point of output.
func (d *buildkitTraceDecoder) emit(out *buildEventSender, ev runtime.BuildEvent) {
	out.send(ev)
}

// lineCut returns where to split b (len(b) > limit) so the first piece
// is at most limit bytes and, when b is valid UTF-8, ends on a rune
// boundary.
func lineCut(b []byte, limit int) int {
	for cut := limit; cut > limit-utf8.UTFMax && cut > 0; cut-- {
		if utf8.RuneStart(b[cut]) {
			return cut
		}
	}
	return limit
}

// streamName maps a BuildKit VertexLog stream number to the event
// stream name. BuildKit uses 1 for stdout and 2 for stderr; anything
// else is reported as stdout.
func streamName(stream int64) string {
	if stream == buildkitStreamStderr {
		return "stderr"
	}
	return "stdout"
}
