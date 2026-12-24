package ai

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"mime"
)

// maxHeld is how much of an answer a Reader keeps: one event of a stream, or a
// whole JSON answer. Of what is larger, only the end is read: that is where the
// usage is. A caller can make an answer long, with logprobs for example.
const (
	maxHeld = 4 << 20
	maxTail = 64 << 10
)

// Reader passes an answer through and reads its usage on the way.
type Reader struct {
	format    Format
	path      string
	body      io.ReadCloser
	stream    bool
	hideUsage bool

	held    []byte // the current event, or the JSON answer so far
	tooBig  bool   // it is larger than maxHeld, so held is empty
	tail    []byte // with tooBig: its end, at least maxTail
	hasText bool   // the current line isn't empty

	out []byte // with hideUsage: checked and not yet read by the caller
	err error  // with hideUsage: what the body returned after out

	usage    Usage
	reported bool  // the output side is in usage
	final    bool  // the provider has said its last word
	text     int64 // bytes of output seen
}

// NewReader reads the answer to a Metered request. With hideUsage, the usage
// chunk of a streamed Chat Completion is removed; everything else stays
// byte for byte as it is.
func NewReader(f Format, path, contentType string, body io.ReadCloser, hideUsage bool) *Reader {
	mt, _, _ := mime.ParseMediaType(contentType)
	stream := mt == "text/event-stream"
	return &Reader{
		format: f, path: path, body: body, stream: stream,
		hideUsage: hideUsage && stream && f == OpenAI && path == chatPath,
	}
}

// Close closes the answer.
func (r *Reader) Close() error { return r.body.Close() }

// Read implements io.Reader.
func (r *Reader) Read(p []byte) (int, error) {
	if !r.hideUsage {
		n, err := r.body.Read(p)
		r.feed(p[:n])
		if err != nil {
			r.end()
		}
		return n, err
	}
	for len(p) > 0 && len(r.out) == 0 && r.err == nil {
		var n int
		n, r.err = r.body.Read(p) // p is only scratch space here
		r.out = r.out[:0]
		r.feed(p[:n])
		if r.err != nil {
			r.end()
		}
	}
	n := copy(p, r.out)
	r.out = r.out[n:]
	if len(r.out) == 0 {
		return n, r.err
	}
	return n, nil
}

// Result is valid after the last Read. final is false if the answer ended
// without the provider's last word. u then has what was known: the input side
// if it was reported, and the larger of the reported output and an estimate
// from the text that arrived.
func (r *Reader) Result() (u Usage, final bool) {
	if !r.stream && !r.final {
		var a answer
		if r.tooBig {
			a.Usage = lastUsage(r.tail)
		} else {
			r.text = int64(len(r.held))
			_ = json.Unmarshal(r.held, &a, lenient) // cut off: no usage
		}
		r.report(a.Usage)
		r.final = r.reported
	}
	u = r.usage
	if !r.final {
		u.Output = max(u.Output, r.text/bytesPerToken)
	}
	return u, r.final
}

// feed reads along: a JSON answer is kept for Result, a stream is split into
// events.
//
// shortcut: lines that end with a lone CR, which SSE allows, aren't recognised.
// Their usage would be estimated. No known provider sends them.
func (r *Reader) feed(b []byte) {
	if !r.stream {
		r.hold(b)
		return
	}
	for len(b) > 0 {
		line, rest, whole := bytes.Cut(b, []byte("\n"))
		if whole {
			line = b[:len(line)+1]
		}
		r.hold(line)
		if len(bytes.TrimRight(line, "\r\n")) > 0 {
			r.hasText = true
		}
		if whole {
			if !r.hasText { // an empty line ends an event
				r.endEvent()
			}
			r.hasText = false
		}
		b = rest
	}
}

// hold keeps b, unless there would be too much.
func (r *Reader) hold(b []byte) {
	if !r.tooBig && len(r.held)+len(b) > maxHeld {
		r.tooBig = true
		if r.hideUsage {
			r.out = append(r.out, r.held...)
		}
		r.tail = append(r.tail[:0], r.held[max(0, len(r.held)-maxTail):]...)
		r.held = nil
	}
	if !r.tooBig {
		r.held = append(r.held, b...)
		return
	}
	if r.hideUsage {
		r.out = append(r.out, b...)
	}
	r.tail = append(r.tail, b[max(0, len(b)-maxTail):]...)
	if n := len(r.tail); n > 2*maxTail { // not each time: that would copy a lot
		r.tail = append(r.tail[:0], r.tail[n-maxTail:]...)
	}
}

// lastUsage finds the last usage object in the end of a JSON answer, or returns
// nil. Quotes inside a string are escaped, so text can't look like one.
func lastUsage(tail []byte) jsontext.Value {
	for {
		i := bytes.LastIndex(tail, []byte(`"usage"`))
		if i < 0 {
			return nil
		}
		rest, ok := bytes.CutPrefix(bytes.TrimLeft(tail[i+len(`"usage"`):], " \t\r\n"), []byte(":"))
		if ok {
			v, err := jsontext.NewDecoder(bytes.NewReader(rest), lenient).ReadValue()
			if err == nil && v.Kind() == '{' {
				return v
			}
		}
		tail = tail[:i]
	}
}

func (r *Reader) endEvent() {
	hide := false
	if !r.tooBig {
		hide = r.event(r.held)
	} else if r.format == OpenAI { // only the last event of an answer has usage
		r.report(lastUsage(r.tail))
		r.final = r.reported && r.path == responsesPath
	}
	if r.hideUsage && !hide {
		r.out = append(r.out, r.held...)
	}
	r.held, r.tooBig = r.held[:0], false
}

// end takes what is left of a stream. The last event may lack its empty line.
func (r *Reader) end() {
	if r.stream && len(r.held) > 0 {
		r.endEvent()
	}
}

// event is a message of any of the three APIs, as far as it matters here. What
// differs between them is parsed later, so that a surprise in one field doesn't
// lose the others.
type event struct {
	Type     string         `json:"type"`
	Usage    jsontext.Value `json:"usage"`    // message_delta, Chat Completions
	Message  jsontext.Value `json:"message"`  // message_start
	Response jsontext.Value `json:"response"` // Responses

	Delta   jsontext.Value `json:"delta"` // Anthropic: an object; Responses: a string
	Choices []struct {
		Delta jsontext.Value `json:"delta"`
	} `json:"choices"`
}

type answer struct {
	Usage jsontext.Value `json:"usage"`
}

func usageOf(message jsontext.Value) jsontext.Value {
	var a answer
	_ = json.Unmarshal(message, &a, lenient)
	return a.Usage
}

// lenient reads what a provider sends, even if it isn't strictly valid.
var lenient = json.JoinOptions(jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))

// event reads one event of a stream. It reports whether it is only there
// because the gateway asked for usage.
func (r *Reader) event(b []byte) (onlyUsage bool) {
	b = data(b)
	if len(b) == 0 {
		return false
	}
	if string(b) == "[DONE]" {
		r.final = r.final || r.reported
		return false
	}
	var e event
	if json.Unmarshal(b, &e, lenient) != nil {
		return false
	}
	r.text += textSize(e.Delta)
	for _, c := range e.Choices {
		r.text += textSize(c.Delta)
	}
	switch {
	case r.format == Anthropic:
		switch e.Type {
		case "message_start":
			r.report(usageOf(e.Message))
			r.reported = false // its output is only a first guess
		case "message_delta":
			r.report(e.Usage)
		case "message_stop":
			r.final = r.reported
		}
	case r.path == responsesPath:
		switch e.Type {
		case "response.completed", "response.incomplete", "response.failed":
			r.report(usageOf(e.Response))
			r.final = r.reported
		}
	case e.Usage.Kind() == '{':
		r.report(e.Usage)
		// Some servers report usage so far with every chunk.
		if len(e.Choices) == 0 {
			r.final = r.reported
			return true
		}
	}
	return false
}

func (r *Reader) report(usage jsontext.Value) {
	var w wireUsage
	if usage.Kind() == '{' && json.Unmarshal(usage, &w, lenient) == nil && r.usage.update(r.format, w) {
		r.reported = true
	}
}

// data returns the payload of an event: its data lines, joined.
func data(event []byte) []byte {
	var d []byte
	for line := range bytes.Lines(event) {
		v, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		v = bytes.TrimPrefix(bytes.TrimRight(v, "\r\n"), []byte(" "))
		if d == nil {
			d = v[:len(v):len(v)] // almost always the only one; appending copies it
			continue
		}
		d = append(append(d, '\n'), v...)
	}
	return d
}

// textSize is the size of the text in a delta, in any format.
func textSize(delta jsontext.Value) int64 {
	if delta.Kind() != '{' {
		return size(delta)
	}
	type function struct {
		Arguments jsontext.Value `json:"arguments"`
	}
	var d struct {
		Text        jsontext.Value `json:"text"` // Anthropic
		Thinking    jsontext.Value `json:"thinking"`
		PartialJSON jsontext.Value `json:"partial_json"`

		Content      jsontext.Value `json:"content"` // Chat Completions
		Refusal      jsontext.Value `json:"refusal"`
		FunctionCall function       `json:"function_call"`
		ToolCalls    []struct {
			Function function `json:"function"`
		} `json:"tool_calls"`

		Reasoning        jsontext.Value `json:"reasoning"` // compatible servers: one or both
		ReasoningContent jsontext.Value `json:"reasoning_content"`
	}
	_ = json.Unmarshal(delta, &d, lenient) // what it read before an error counts
	n := size(d.Text) + size(d.Thinking) + size(d.PartialJSON) + size(d.Content) + size(d.Refusal) +
		size(d.FunctionCall.Arguments) + max(size(d.Reasoning), size(d.ReasoningContent))
	for _, c := range d.ToolCalls {
		n += size(c.Function.Arguments)
	}
	return n
}

// size is the length of a string, or of a list or an object as it is.
func size(v jsontext.Value) int64 {
	switch v.Kind() {
	case '"':
		b, _ := jsontext.AppendUnquote(nil, v)
		return int64(len(b))
	case '[', '{':
		return int64(len(v))
	}
	return 0
}
