package egress

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"github.com/Helms-AI/harness-router/internal/ir"
	"io"
	"strings"
)

type frameData struct {
	data  bytes.Buffer
	large *replay
	size  int
}

func (d *frameData) reset() {
	d.data.Reset()
	if d.large != nil {
		d.large.close()
		d.large = nil
	}
	d.size = 0
}
func (d *frameData) append(piece []byte, allowLarge bool) error {
	if len(piece) > 256<<20-d.size {
		return errors.New("SSE event exceeds replay limit")
	}
	d.size += len(piece)
	if d.large == nil && d.size <= maxFrame {
		d.data.Write(piece)
		return nil
	}
	if !allowLarge {
		return errors.New("SSE event exceeds limit")
	}
	if d.large == nil {
		d.large = &replay{}
		if e := d.large.appendRaw(d.data.Bytes()); e != nil {
			return e
		}
		d.data.Reset()
	}
	return d.large.appendRaw(bytes.Clone(piece))
}

type budgetWriter struct {
	io.Writer
	remaining int
}

func (w *budgetWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		return 0, errors.New("metadata exceeds limit")
	}
	w.remaining -= len(p)
	return w.Writer.Write(p)
}
func (d *frameData) field(path ...string) any {
	r, e := d.large.reader()
	if e != nil {
		return nil
	}
	var b bytes.Buffer
	if extractField(bufio.NewReader(r), path, &budgetWriter{Writer: &b, remaining: 64 << 10}) != nil {
		return nil
	}
	var v any
	if json.Unmarshal(b.Bytes(), &v) != nil {
		return nil
	}
	return v
}

// Final Responses events echo output already streamed in deltas. For a large
// echo, only inspect completion metadata and indexes; the text never enters
// the heap a second time. Delta-only gateways cannot fabricate missing output.
func (s *streamState) largeFrame(d *frameData, event string) error {
	if s.source != "responses" {
		return errors.New("unexpected oversized SSE event")
	}
	if event == "" {
		event = ir.Str(d.field("type"))
	}
	if len(s.order) == 0 {
		return errors.New("oversized response omitted incremental output")
	}
	switch event {
	case "response.completed", "response.incomplete":
		resp := O{"usage": d.field("response", "usage")}
		if event == "response.incomplete" {
			resp["incomplete_details"] = d.field("response", "incomplete_details")
		}
		return s.consume(O{"type": event, "response": resp})
	case "response.output_item.done":
		index := ir.Num(d.field("output_index"))
		found := false
		for _, p := range s.order {
			if p.key.index == index {
				found = true
				if e := s.closePart(p); e != nil {
					return e
				}
			}
		}
		if !found {
			return errors.New("oversized output item omitted its deltas")
		}
		return nil
	case "response.output_text.done", "response.function_call_arguments.done", "response.content_part.done", "response.refusal.done":
		return nil
	default:
		return errors.New("oversized event must repeat previously streamed output")
	}
}
func (s *streamState) readFrames(src io.Reader, flush func() error) error {
	r := bufio.NewReaderSize(src, 16<<10)
	var d frameData
	defer d.reset()
	event := ""
	lineStart := true
	dataLine := false
	process := func() error {
		defer d.reset()
		if d.size == 0 {
			return nil
		}
		if d.large != nil {
			if e := s.largeFrame(&d, event); e != nil {
				return e
			}
			return flush()
		}
		raw := bytes.TrimSpace(d.data.Bytes())
		if len(raw) == 0 {
			return nil
		}
		if bytes.Equal(raw, []byte("[DONE]")) {
			if s.source == "chat" {
				s.terminal = true
			}
			return nil
		}
		var o O
		if e := json.Unmarshal(raw, &o); e != nil || o == nil {
			return errors.New("invalid upstream SSE data")
		}
		if e := s.consume(o); e != nil {
			return e
		}
		return flush()
	}
	for {
		line, e := r.ReadSlice('\n')
		partial := e == bufio.ErrBufferFull
		if e != nil && !partial && e != io.EOF {
			return e
		}
		if !partial {
			line = bytes.TrimSuffix(line, []byte("\n"))
			line = bytes.TrimSuffix(line, []byte("\r"))
		}
		if lineStart {
			if len(line) == 0 {
				if e := process(); e != nil {
					return e
				}
				event = ""
				dataLine = false
			} else if bytes.HasPrefix(line, []byte("event:")) {
				if partial {
					return errors.New("event name too long")
				}
				event = string(bytes.TrimSpace(line[6:]))
				dataLine = false
			} else if dataLine = bytes.HasPrefix(line, []byte("data:")); dataLine {
				if d.size != 0 {
					if e := d.append([]byte{'\n'}, s.source == "responses"); e != nil {
						return e
					}
				}
				line = bytes.TrimPrefix(line[5:], []byte(" "))
			}
		}
		if dataLine {
			allow := s.source == "responses" && (event == "" || strings.HasSuffix(event, ".done") || event == "response.completed" || event == "response.incomplete")
			if e := d.append(line, allow); e != nil {
				return e
			}
		}
		lineStart = !partial
		if e == io.EOF {
			return process()
		}
	}
}
