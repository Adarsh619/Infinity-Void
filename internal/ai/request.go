// Package ai knows the APIs of AI providers: which endpoints they have, what a
// request may cost and what an answer did cost. It knows nothing about limits,
// routing or config.
//
// Its errors never contain a part of a request or an answer.
package ai

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
)

// Format is the API that a provider speaks.
type Format string

// The formats.
const (
	Anthropic Format = "anthropic"
	OpenAI    Format = "openai" // Chat Completions and Responses
)

// Endpoint says what an AI route does with a request.
type Endpoint int

// The kinds of endpoints.
const (
	NotAllowed Endpoint = iota // its usage can't be measured
	Unmetered                  // uses no tokens
	Metered                    // answers with its usage
)

// Classify looks up an endpoint; path is without the route's prefix.
func Classify(f Format, method, path string) Endpoint {
	if f != Anthropic && f != OpenAI {
		return NotAllowed
	}
	switch method {
	case "GET":
		id, one := strings.CutPrefix(path, "/v1/models/")
		if path == "/v1/models" || one && id != "" && !strings.Contains(id, "/") {
			return Unmetered
		}
	case "POST":
		switch {
		case f == Anthropic && path == "/v1/messages", f == OpenAI && (path == chatPath || path == responsesPath):
			return Metered
		case f == Anthropic && path == "/v1/messages/count_tokens":
			return Unmetered
		}
	}
	return NotAllowed
}

const (
	chatPath      = "/v1/chat/completions"
	responsesPath = "/v1/responses"

	bytesPerToken = 4
	// itemTokens is what an image or a file counts. Its size says little: by
	// size, one screenshot would look like a book.
	itemTokens = 1600
)

// Request is what the gateway needs to know about a request before the answer.
type Request struct {
	Stream         bool
	EstimatedInput int64  // tokens
	MaxOutput      int64  // the request's own limit, times n; 0 = none given
	Body           []byte // what to send: the original bytes unless usage had to be asked for
	HideUsage      bool   // the client didn't ask for the usage chunk, so remove it again
}

// The errors of ParseRequest.
var (
	ErrNotObject  = errors.New("the body is not a JSON object")
	ErrBackground = errors.New("background answers can't be measured")
)

// fields are the names ParseRequest looks at.
var fields = [...]string{"stream", "background", "stream_options", "max_tokens", "max_completion_tokens", "max_output_tokens", "n"}

// maxOptions is the largest stream_options that is read; real ones have about 50 bytes.
const maxOptions = 4 << 10

// ParseRequest reads the body of a Metered request. It never changes body.
func ParseRequest(f Format, path string, body []byte) (Request, error) {
	r := Request{Body: body}
	// Duplicate names are only looked for in fields: a body can have millions of names.
	dec := jsontext.NewDecoder(bytes.NewBuffer(body), jsontext.AllowDuplicateNames(true)) // a Buffer is parsed in place
	if t, err := dec.ReadToken(); err != nil || t.Kind() != '{' {
		return Request{}, ErrNotObject
	}
	first := int(dec.InputOffset())
	var values [len(fields)]jsontext.Value // parts of body
	var optStart, optEnd int
	var name []byte
	for dec.PeekKind() != '}' {
		raw, err := dec.ReadValue()
		if err != nil {
			return Request{}, ErrNotObject
		}
		name, _ = jsontext.AppendUnquote(name[:0], raw)
		v, err := dec.ReadValue()
		if err != nil {
			return Request{}, ErrNotObject
		}
		for i, field := range fields {
			if len(name) != len(field) || !strings.EqualFold(string(name), field) {
				continue
			}
			// The provider could read the other one of two, and some servers
			// ignore case: then the gateway would measure something else.
			if string(name) != field || values[i] != nil {
				return Request{}, ErrNotObject
			}
			end := int(dec.InputOffset())
			values[i] = body[end-len(v) : end]
			if field == "stream_options" {
				optStart, optEnd = end-len(v), end
			}
		}
	}
	if _, err := dec.ReadToken(); err != nil { // the closing brace
		return Request{}, ErrNotObject
	}
	if _, err := dec.ReadToken(); err != io.EOF {
		return Request{}, ErrNotObject
	}
	stream, background, options := values[0], values[1], values[2]
	maxTokens, maxCompletion, maxOutput, n := number(values[3]), number(values[4]), number(values[5]), number(values[6])

	r.Stream = truthy(stream)
	switch {
	case f == OpenAI && path == responsesPath:
		if truthy(background) {
			return Request{}, ErrBackground
		}
		r.MaxOutput = maxOutput
	case f == OpenAI:
		if maxCompletion == 0 {
			maxCompletion = maxTokens
		}
		r.MaxOutput = mul(maxCompletion, max(n, 1))
		if !r.Stream {
			break
		}
		if options == nil {
			optStart, optEnd = first, first
		}
		opts, err := askForUsage(options)
		if err != nil {
			return Request{}, err
		}
		if opts != nil {
			r.Body = append(append(append(make([]byte, 0, len(body)+len(opts)), body[:optStart]...), opts...), body[optEnd:]...)
			r.HideUsage = true
		}
	default:
		r.MaxOutput = maxTokens
	}
	r.EstimatedInput = estimate(body)
	return r, nil
}

// askForUsage sets include_usage in stream_options, without which a streamed
// Chat Completion doesn't say what it cost. It returns nil if the client has
// done so. If there are no options, the result is the whole field with a comma.
func askForUsage(options jsontext.Value) ([]byte, error) {
	opts := map[string]jsontext.Value{}
	if len(options) > maxOptions || options != nil && json.Unmarshal(options, &opts) != nil {
		return nil, ErrNotObject
	}
	if opts["include_usage"].Kind() == 't' {
		return nil, nil
	}
	out := map[string]jsontext.Value{"include_usage": jsontext.Value("true")}
	for name, v := range opts {
		if !strings.EqualFold(name, "include_usage") {
			out[name] = v
		}
	}
	b, err := json.Marshal(out, json.Deterministic(true))
	if err != nil {
		return nil, ErrNotObject
	}
	if options == nil {
		b = append(append([]byte(`"stream_options":`), b...), ',') // "stream" at least follows
	}
	return b, nil
}

// truthy is true for everything but a missing value, null and false: a server
// may take 1 or "true" for true.
func truthy(v jsontext.Value) bool {
	return len(v) > 0 && v.Kind() != 'n' && v.Kind() != 'f'
}

// number is a count from a request: 0 if v isn't a positive number.
func number(v jsontext.Value) int64 {
	if n, err := strconv.ParseInt(string(v), 10, 64); err == nil {
		return max(n, 0)
	}
	x, err := strconv.ParseFloat(string(v), 64)
	switch {
	case v.Kind() != '0' || x <= 0:
		return 0
	case err != nil || x >= math.MaxInt64:
		return math.MaxInt64
	}
	return int64(x)
}

// estimate guesses the input tokens of a valid JSON object: all its text, names
// and numbers included, and a fixed number for each image or file.
func estimate(body []byte) int64 {
	var size, items int64
	var holdsFile bool // the last name read is a field for images and files
	var buf []byte
	dec := jsontext.NewDecoder(bytes.NewBuffer(body), jsontext.AllowDuplicateNames(true)) // ParseRequest has checked it
	for {
		switch dec.PeekKind() {
		case '{', '}', '[', ']':
			if _, err := dec.ReadToken(); err != nil {
				return size/bytesPerToken + items*itemTokens
			}
			size++
			continue
		}
		in, count := dec.StackIndex(dec.StackDepth())
		raw, err := dec.ReadValue()
		if err != nil {
			return size/bytesPerToken + items*itemTokens
		}
		if raw.Kind() == '"' {
			buf, _ = jsontext.AppendUnquote(buf[:0], raw)
		} else {
			buf = append(buf[:0], raw...)
		}
		switch {
		case in == '{' && count%2 == 0:
			switch string(buf) {
			case "data", "file_data", "url", "image_url", "file_url":
				holdsFile = true
			default:
				holdsFile = false
			}
			size += int64(len(buf))
		case in == '{' && holdsFile && isBase64(buf):
			items++
		default:
			size += int64(len(buf))
		}
	}
}

// isBase64 reports whether s is Base64 data or a data URL with it, and more
// than a few bytes. The fields for files can hold text too.
func isBase64(s []byte) bool {
	if rest, ok := bytes.CutPrefix(s, []byte("data:")); ok {
		_, s, _ = bytes.Cut(rest, []byte(";base64,"))
	}
	if len(s) <= 1<<10 {
		return false
	}
	for _, c := range s {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '+', c == '/', c == '=', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// mul multiplies two numbers >= 0 and stops at the largest one.
func mul(a, b int64) int64 {
	if b != 0 && a > math.MaxInt64/b {
		return math.MaxInt64
	}
	return a * b
}
