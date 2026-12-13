package egress

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"github.com/Helms-AI/harness-router/internal/ir"
	"io"
	"net/http"
)

// Native framing is forwarded before inspection. The observer only keeps a
// bounded prefix of a line and never changes bytes, ordering or flush timing.
type nativeObserver struct {
	firstContent                      func()
	save                              func(string, func(io.Writer) error)
	captured                          O
	large, completed                  *replay
	captureLine, captureFailed        bool
	protocol, id, event               string
	usage                             Usage
	line, data                        []byte
	truncated, oversize, done, failed bool
}

func (n *nativeObserver) inspect() {
	if bytes.HasPrefix(n.line, []byte("event:")) {
		n.event = string(bytes.TrimSpace(n.line[6:]))
	}
	if bytes.HasPrefix(n.line, []byte("data:")) {
		if n.large != nil && !n.truncated {
			n.appendCapture([]byte{'\n'})
			n.appendCapture(bytes.TrimPrefix(n.line[5:], []byte(" ")))
		} else if !n.truncated && len(n.data)+len(n.line) > 256<<10 && n.save != nil && n.protocol == "responses" {
			n.beginCapture()
			n.oversize = true
		} else if n.truncated || len(n.data)+len(n.line) > 256<<10 {
			n.oversize = true
		} else if !n.oversize {
			if len(n.data) > 0 {
				n.data = append(n.data, '\n')
			}
			n.data = append(n.data, bytes.TrimSpace(n.line[5:])...)
		}
	}
	if len(bytes.TrimSpace(n.line)) == 0 && !n.truncated {
		n.frame()
	}
	n.line = n.line[:0]
	n.truncated = false
	n.captureLine = false
}
func (n *nativeObserver) frame() {
	raw := bytes.TrimSpace(n.data)
	event := n.event
	if n.protocol == "chat" && bytes.Equal(raw, []byte("[DONE]")) {
		n.done = true
	} else if len(raw) > 0 && !n.oversize && (n.firstContent != nil || n.id == "" || bytes.Contains(raw, []byte("usage")) || bytes.Contains(raw, []byte("finishReason")) || bytes.Contains(raw, []byte("error")) || bytes.Contains(raw, []byte("response.completed")) || bytes.Contains(raw, []byte("message_stop"))) {
		var o O
		if json.Unmarshal(raw, &o) == nil && o != nil {
			if t := ir.Str(o["type"]); t != "" {
				event = t
			}
			if n.firstContent != nil && hasGenerated(n.protocol, o) {
				n.firstContent()
				n.firstContent = nil
			}
			n.usage.Merge(usage(o))
			if s := ir.Str(o["id"]); s != "" {
				n.id = s
			}
			if s := ir.Str(o["responseId"]); s != "" {
				n.id = s
			}
			for _, k := range []string{"message", "response"} {
				v := ir.Obj(o[k])
				n.usage.Merge(usage(v))
				if s := ir.Str(v["id"]); s != "" {
					n.id = s
				}
			}
			if n.save != nil && (event == "response.completed" || event == "response.incomplete") {
				n.captured = ir.Obj(o["response"])
			}
			if n.protocol == "gemini" && ir.Str(first(o["candidates"])["finishReason"]) != "" {
				n.done = true
			}
			if o["error"] != nil {
				n.failed = true
			}
		}
	}
	switch event {
	case "message_stop":
		if n.protocol == "anthropic" {
			n.done = true
		}
	case "response.completed", "response.incomplete":
		if n.protocol == "responses" {
			n.done = true
		}
	case "error", "response.failed":
		n.failed = true
	}
	if n.large != nil {
		if !n.captureFailed && n.protocol == "responses" && (event == "response.completed" || event == "response.incomplete" || event == "") {
			// Some compatible providers omit named event lines. Read only their
			// bounded type field before deciding whether to retain this frame.
			if event == "" {
				event = n.field([]string{"type"})
			}
			if event == "response.completed" || event == "response.incomplete" {
				n.done = true
				if n.id == "" {
					n.id = n.field([]string{"response", "id"})
				}
				if n.completed != nil {
					n.completed.close()
				}
				if r, e := n.large.reader(); e == nil {
					var b bytes.Buffer
					if extractField(bufio.NewReader(r), []string{"response", "usage"}, &budgetWriter{Writer: &b, remaining: 64 << 10}) == nil {
						var u O
						if json.Unmarshal(b.Bytes(), &u) == nil {
							n.usage.Merge(usage(O{"usage": u}))
						}
					}
				}
				n.completed = n.large
				n.large = nil
			}
		}
		if n.large != nil {
			n.large.close()
			n.large = nil
		}
	}
	n.captureFailed = false
	n.event = ""
	n.data = n.data[:0]
	n.oversize = false
}
func (n *nativeObserver) field(keys []string) string {
	r, e := n.large.reader()
	if e != nil {
		return ""
	}
	var b bytes.Buffer
	if extractField(bufio.NewReader(r), keys, &budgetWriter{Writer: &b, remaining: 4096}) != nil {
		return ""
	}
	var value string
	if json.Unmarshal(b.Bytes(), &value) != nil {
		return ""
	}
	return value
}
func (n *nativeObserver) appendCapture(data []byte) {
	if !n.captureFailed {
		n.captureFailed = n.large.appendRaw(bytes.Clone(data)) != nil
	}
}
func (n *nativeObserver) beginCapture() {
	if n.large == nil {
		n.large = &replay{}
		if len(n.data) > 0 {
			n.appendCapture(n.data)
			n.appendCapture([]byte{'\n'})
		}
	} else {
		n.appendCapture([]byte{'\n'})
	}
	n.captureLine = true
	n.appendCapture(bytes.TrimPrefix(n.line[5:], []byte(" ")))
}
func (n *nativeObserver) publish() {
	if n.save == nil {
		return
	}
	if n.completed != nil {
		n.save(n.id, func(w io.Writer) error {
			r, e := n.completed.reader()
			if e != nil {
				return e
			}
			return extractField(bufio.NewReader(r), []string{"response"}, w)
		})
	} else if n.captured != nil {
		n.save(n.id, func(w io.Writer) error { return json.NewEncoder(w).Encode(n.captured) })
	}
}
func (n *nativeObserver) observe(chunk []byte) {
	for len(chunk) > 0 {
		i := bytes.IndexByte(chunk, '\n')
		part := chunk
		if i >= 0 {
			part = chunk[:i]
		}
		if n.captureLine {
			n.appendCapture(part)
		} else if !n.truncated {
			space := (256 << 10) - len(n.line)
			if len(part) > space {
				n.line = append(n.line, part[:space]...)
				n.truncated = true
				if n.save != nil && n.protocol == "responses" && (n.event == "response.completed" || n.event == "response.incomplete" || n.event == "") && bytes.HasPrefix(n.line, []byte("data:")) {
					n.beginCapture()
					n.appendCapture(part[space:])
				}
			} else {
				n.line = append(n.line, part...)
			}
		}
		if i < 0 {
			break
		}
		n.inspect()
		chunk = chunk[i+1:]
	}
}
func relayNative(w http.ResponseWriter, r io.Reader, protocol string, save func(string, func(io.Writer) error), firstContent func()) (Usage, string, error) {
	n := nativeObserver{protocol: protocol, save: save, firstContent: firstContent}
	defer func() {
		if n.large != nil {
			n.large.close()
		}
		if n.completed != nil {
			n.completed.close()
		}
	}()
	buf := buffers.Get().(*[]byte)
	defer buffers.Put(buf)
	for {
		size, e := r.Read(*buf)
		if size > 0 {
			chunk := (*buf)[:size]
			if _, err := w.Write(chunk); err != nil {
				return n.usage, n.id, err
			}
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			n.observe(chunk)
		}
		if e != nil {
			if e == io.EOF {
				if len(n.line) > 0 {
					n.inspect()
				}
				n.frame()
				switch {
				case n.failed:
					e = errors.New("upstream reported a stream error")
				case !n.done:
					e = io.ErrUnexpectedEOF
				default:
					n.publish()
					e = nil
				}
			}
			return n.usage, n.id, e
		}
	}
}

func hasGenerated(protocol string, o O) bool {
	switch protocol {
	case "chat":
		d := ir.Obj(first(o["choices"])["delta"])
		if ir.Str(d["content"]) != "" || ir.Str(d["refusal"]) != "" {
			return true
		}
		for _, j := range ir.List(d["tool_calls"]) {
			f := ir.Obj(ir.Obj(j)["function"])
			if ir.Str(f["name"]) != "" || ir.Str(f["arguments"]) != "" {
				return true
			}
		}
	case "anthropic":
		switch ir.Str(o["type"]) {
		case "content_block_start":
			b := ir.Obj(o["content_block"])
			return b["type"] == "tool_use" || (b["type"] == "text" && ir.Str(b["text"]) != "")
		case "content_block_delta":
			d := ir.Obj(o["delta"])
			return ir.Str(d["text"]) != "" || ir.Str(d["partial_json"]) != ""
		}
	case "responses":
		switch ir.Str(o["type"]) {
		case "response.output_text.delta", "response.function_call_arguments.delta", "response.refusal.delta":
			return ir.Str(o["delta"]) != ""
		case "response.output_item.added":
			return ir.Obj(o["item"])["type"] == "function_call"
		}
	case "gemini":
		for _, j := range ir.List(ir.Obj(first(o["candidates"])["content"])["parts"]) {
			p := ir.Obj(j)
			if thought, _ := p["thought"].(bool); !thought && (ir.Str(p["text"]) != "" || p["functionCall"] != nil) {
				return true
			}
		}
	}
	return false
}
