package ai

import (
	"bytes"
	"errors"
	"io"
	"math"
	"os"
	"strings"
	"testing"
	"testing/iotest"
)

const eventStream = "text/event-stream; charset=utf-8"

// What every file in testdata reports, each in its provider's own way.
var traffic = Usage{Input: 100, CacheRead: 900, CacheWrite: 50, Output: 200}

var answers = []struct {
	f                Format
	path, file, mime string
}{
	{Anthropic, messages, "messages.json", "application/json"},
	{Anthropic, messages, "messages.sse", eventStream},
	{OpenAI, chat, "chat.json", "application/json"},
	{OpenAI, chat, "chat.sse", eventStream},
	{OpenAI, responses, "responses.json", "application/json"},
	{OpenAI, responses, "responses.sse", eventStream},
	{OpenAI, responses, "responses_incomplete.sse", eventStream},
}

func file(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// read passes b through a Reader in reads of size bytes.
func read(t testing.TB, f Format, path, mime string, b []byte, hide bool, size int) ([]byte, *Reader) {
	t.Helper()
	r := NewReader(f, path, mime, io.NopCloser(bytes.NewReader(b)), hide)
	var out bytes.Buffer
	if _, err := io.CopyBuffer(&out, struct{ io.Reader }{r}, make([]byte, size)); err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), r
}

func TestUsage(t *testing.T) {
	for _, a := range answers {
		_, r := read(t, a.f, a.path, a.mime, file(t, a.file), false, 512)
		if u, final := r.Result(); u != traffic || !final {
			t.Errorf("%s: %+v, final %v; want %+v", a.file, u, final, traffic)
		}
	}
}

func TestCost(t *testing.T) {
	for name, tc := range map[string]struct {
		u    Usage
		w    Weights
		want int64
	}{
		"default":  {traffic, Weights{1, 1, 0, 1}, 350},
		"weighted": {traffic, Weights{1, 5, 0, 2}, 1200},
		"all":      {traffic, Weights{1, 1, 1, 1}, 1250},
		"huge":     {Usage{Input: math.MaxInt64, Output: math.MaxInt64}, Weights{2, 2, 0, 0}, math.MaxInt64},
		"nothing":  {Usage{}, Weights{1, 1, 0, 1}, 0},
	} {
		if got := tc.u.Cost(tc.w); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
}

// An answer that breaks off must not look finished, and what was sent counts.
func TestReaderUnfinished(t *testing.T) {
	for _, a := range answers {
		b := file(t, a.file)
		_, r := read(t, a.f, a.path, a.mime, b[:len(b)*2/3], false, 512)
		u, final := r.Result()
		if final || u.Output < 20 || u.Output >= 200 {
			t.Errorf("%s: %+v, final %v; want an estimate of the output", a.file, u, final)
		}
		if a.file == "messages.sse" && (u.Input != 100 || u.CacheRead != 900 || u.CacheWrite != 50) {
			t.Errorf("%s: %+v, want the input side", a.file, u)
		}
	}
	// The last cumulative number counts if it is larger than the text.
	b, _, _ := bytes.Cut(file(t, "messages.sse"), []byte("event: message_stop"))
	_, r := read(t, Anthropic, messages, eventStream, b, false, 512)
	if u, final := r.Result(); final || u.Output != 200 {
		t.Errorf("without message_stop: %+v, final %v", u, final)
	}
}

// Servers that only resemble OpenAI report usage in other chunks.
func TestReaderCompatibleServers(t *testing.T) {
	const usage = `"usage":{"prompt_tokens":10,"completion_tokens":4}`
	want := Usage{Input: 10, Output: 4}
	for name, stream := range map[string]string{
		"with the last choice": "data: {\"choices\":[{\"delta\":{}}]," + usage + "}\n\ndata: [DONE]\n\n",
		"CRLF, no space":       "data:{\"choices\":[]," + usage + "}\r\n\r\ndata:[DONE]\r\n\r\n",
		"no blank line at end": "data: {\"choices\":[]," + usage + "}",
		"in two data lines":    "data: {\"choices\":[],\ndata: " + usage + "}\n\n",
		"comments between":     ": keep-alive\n\ndata: {\"choices\":[]," + usage + "}\n\n",
	} {
		_, r := read(t, OpenAI, chat, eventStream, []byte(stream), false, 7)
		if u, final := r.Result(); u != want || !final {
			t.Errorf("%s: %+v, final %v", name, u, final)
		}
	}
	_, r := read(t, OpenAI, chat, "application/json", []byte(`{"usage":{"prompt_tokens":-5,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":9}}}`), false, 512)
	if u, _ := r.Result(); u != (Usage{CacheRead: 9, Output: 4}) {
		t.Errorf("negative input: %+v", u)
	}
}

// Short streams, each with exactly what must be counted.
func TestReaderEvents(t *testing.T) {
	const start = `{"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":1}}}`
	delta := func(d string) string { return `{"choices":[{"delta":` + d + `}]}` }
	block := func(d string) string { return `{"type":"content_block_delta","delta":` + d + `}` }
	for name, tc := range map[string]struct {
		f      Format
		path   string
		events []string
		want   Usage
		final  bool
	}{
		"only the start":   {Anthropic, messages, []string{start, `{"type":"message_stop"}`}, Usage{Input: 10, Output: 1}, false},
		"thinking":         {Anthropic, messages, []string{start, block(`{"type":"thinking_delta","thinking":"12345678"}`)}, Usage{Input: 10, Output: 2}, false},
		"tool input":       {Anthropic, messages, []string{start, block(`{"type":"input_json_delta","partial_json":"{\"a\": 1}"}`)}, Usage{Input: 10, Output: 2}, false},
		"error in between": {Anthropic, messages, []string{start, `{"type":"error","error":{"type":"overloaded_error"}}`}, Usage{Input: 10, Output: 1}, false},
		"compaction": {Anthropic, messages, []string{start,
			`{"type":"message_delta","usage":{"input_tokens":23000,"output_tokens":1000,"iterations":[{"type":"compaction","input_tokens":180000,"output_tokens":3500},{"type":"message","input_tokens":23000,"output_tokens":1000,"cache_read_input_tokens":5,"cache_creation_input_tokens":6}]}}`,
			`{"type":"message_delta","usage":{"output_tokens":1000}}`, `{"type":"message_stop"}`},
			Usage{Input: 203000, Output: 4500, CacheRead: 5, CacheWrite: 6}, true},
		"content":             {OpenAI, chat, []string{delta(`{"content":"12345678"}`)}, Usage{Output: 2}, false},
		"content in parts":    {OpenAI, chat, []string{delta(`{"content":[{"text":"12345678"}]}`)}, Usage{Output: 5}, false},
		"refusal":             {OpenAI, chat, []string{delta(`{"content":null,"refusal":"12345678"}`)}, Usage{Output: 2}, false},
		"reasoning":           {OpenAI, chat, []string{delta(`{"reasoning":"12345678","reasoning_content":"12345678"}`)}, Usage{Output: 2}, false},
		"tool call":           {OpenAI, chat, []string{delta(`{"tool_calls":[{"function":{"arguments":"12345678"}}]}`)}, Usage{Output: 2}, false},
		"function call":       {OpenAI, chat, []string{delta(`{"function_call":{"arguments":"12345678"}}`)}, Usage{Output: 2}, false},
		"usage so far":        {OpenAI, chat, []string{`{"choices":[{"delta":{}}],"usage":{"prompt_tokens":10,"completion_tokens":4}}`}, Usage{Input: 10, Output: 4}, false},
		"floats":              {OpenAI, chat, []string{`{"choices":[],"usage":{"prompt_tokens":10.0,"completion_tokens":4}}`}, Usage{Input: 10, Output: 4}, true},
		"both spellings":      {OpenAI, chat, []string{`{"choices":[],"usage":{"input_tokens":10,"output_tokens":4,"prompt_tokens":0,"completion_tokens":0}}`}, Usage{Input: 10, Output: 4}, true},
		"message is a string": {OpenAI, chat, []string{`{"message":"ok","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":4}}`}, Usage{Input: 10, Output: 4}, true},
		"not strictly valid":  {OpenAI, chat, []string{"{\"id\":1,\"id\":\"\xff\",\"choices\":[],\"usage\":{\"completion_tokens\":4}}"}, Usage{Output: 4}, true},
		"failed":              {OpenAI, responses, []string{`{"type":"response.failed","response":{"usage":{"input_tokens":10,"output_tokens":4}}}`}, Usage{Input: 10, Output: 4}, true},
	} {
		stream := "data: " + strings.Join(tc.events, "\n\ndata: ") + "\n\n"
		for _, hide := range []bool{false, true} {
			got, r := read(t, tc.f, tc.path, eventStream, []byte(stream), hide, 512)
			if u, final := r.Result(); u != tc.want || final != tc.final {
				t.Errorf("%s: %+v, final %v; want %+v, %v", name, u, final, tc.want, tc.final)
			}
			if tc.path != chat && string(got) != stream {
				t.Errorf("%s, hide %v: changed", name, hide)
			}
		}
	}
}

func TestResultTwice(t *testing.T) {
	text := `{"text":"` + strings.Repeat("a", 4000) + `"`
	for name, body := range map[string]string{"cut off": text, "without usage": text + `}`} {
		_, r := read(t, OpenAI, chat, "application/json", []byte(body), false, 512)
		first, _ := r.Result()
		if again, final := r.Result(); first.Output < 1000 || again != first || final {
			t.Errorf("%s: %+v, then %+v, final %v", name, first, again, final)
		}
	}
}

func TestReaderContract(t *testing.T) {
	b := file(t, "messages.sse")
	if err := iotest.TestReader(NewReader(Anthropic, messages, eventStream, io.NopCloser(bytes.NewReader(b)), false), b); err != nil {
		t.Error(err)
	}
	b, _, _ = bytes.Cut(file(t, "chat.sse"), []byte("data: [DONE]"))
	b = b[:bytes.LastIndex(b, []byte("data: "))] // without the usage chunk
	if err := iotest.TestReader(NewReader(OpenAI, chat, eventStream, io.NopCloser(bytes.NewReader(b)), true), b); err != nil {
		t.Error(err)
	}
	r := NewReader(OpenAI, chat, eventStream, io.NopCloser(bytes.NewReader(b)), true)
	if n, err := r.Read(nil); n != 0 || err != nil {
		t.Errorf("empty read: %d, %v", n, err)
	}
}

func TestReaderBigLastEvent(t *testing.T) {
	big := `"x":"` + strings.Repeat("a", 5<<20) + `"`
	body := `data: {"type":"response.completed","response":{` + big + `,"usage":{"input_tokens":10,"output_tokens":4},"user":null}}` + "\n\n"
	got, r := read(t, OpenAI, responses, eventStream, []byte(body), false, 32<<10)
	if u, final := r.Result(); u != (Usage{Input: 10, Output: 4}) || !final || string(got) != body {
		t.Errorf("%+v, final %v", u, final)
	}
}

func TestReaderNoUsage(t *testing.T) {
	for name, tc := range map[string]struct{ mime, body string }{
		"no usage": {"application/json", `{"id":"x"}`},
		"null":     {"application/json", `{"usage":null}`},
		"HTML":     {"text/html", `<html>`},
		"empty":    {"", ``},
		"stream":   {eventStream, "data: {\"choices\":[],\"usage\":null}\n\ndata: [DONE]\n\n"},
		"failed":   {eventStream, "data: {\"type\":\"response.failed\",\"response\":{\"usage\":null}}\n\n"},
	} {
		for _, path := range []string{chat, responses} {
			_, r := read(t, OpenAI, path, tc.mime, []byte(tc.body), false, 512)
			if u, final := r.Result(); final {
				t.Errorf("%s: %+v counts as final", name, u)
			}
		}
	}
}

func TestReaderPassesBytesThrough(t *testing.T) {
	for _, a := range answers {
		b := file(t, a.file)
		want := b
		if a.file == "chat.sse" {
			i := bytes.Index(b, []byte(`"choices": [], "usage"`))
			start, end := bytes.LastIndex(b[:i], []byte("data: ")), i+bytes.Index(b[i:], []byte("data: [DONE]"))
			want = append(bytes.Clone(b[:start]), b[end:]...)
		}
		for _, size := range []int{1, 7, 64 << 10} {
			if got, _ := read(t, a.f, a.path, a.mime, b, false, size); !bytes.Equal(got, b) {
				t.Errorf("%s in reads of %d: changed", a.file, size)
			}
			got, r := read(t, a.f, a.path, a.mime, b, true, size)
			if !bytes.Equal(got, want) {
				t.Errorf("%s in reads of %d, usage hidden:\n%s\nwant\n%s", a.file, size, got, want)
			}
			if u, final := r.Result(); u != traffic || !final {
				t.Errorf("%s in reads of %d, usage hidden: %+v, final %v", a.file, size, u, final)
			}
		}
	}
}

// Each event must be passed on before the next one arrives, also while usage
// is being hidden.
func TestReaderDoesNotHoldEvents(t *testing.T) {
	for _, hide := range []bool{false, true} {
		pr, pw := io.Pipe()
		r := NewReader(OpenAI, chat, eventStream, pr, hide)
		buf := make([]byte, 512)
		for range 3 {
			const ev = "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
			go func() { _, _ = pw.Write([]byte(ev)) }()
			if n, err := r.Read(buf); err != nil || string(buf[:n]) != ev {
				t.Fatalf("hide %v: %q, %v", hide, buf[:n], err)
			}
		}
		_ = r.Close()
		if _, err := pw.Write([]byte("x")); err == nil {
			t.Error("Close didn't reach the answer")
		}
	}
}

func TestReaderErrorAfterData(t *testing.T) {
	broken := errors.New("connection reset")
	for _, hide := range []bool{false, true} {
		const part = "data: {\"choices\":[{\"delta\":{\"content\":\"hi"
		r := NewReader(OpenAI, chat, eventStream, io.NopCloser(io.MultiReader(strings.NewReader(part), iotest.ErrReader(broken))), hide)
		got, err := io.ReadAll(r)
		if string(got) != part || !errors.Is(err, broken) {
			t.Errorf("hide %v: %q, %v", hide, got, err)
		}
	}
}

func TestReaderBounds(t *testing.T) {
	const usage = `"usage":{"prompt_tokens":10,"completion_tokens":4}`
	big := `"x":"` + strings.Repeat("a", 5<<20) + `"`
	last := "data: {\"choices\":[]," + usage + "}\n\n"
	for name, tc := range map[string]struct {
		mime, body, want string
		final            bool
	}{
		"JSON, usage last":  {"application/json", `{` + big + `, "usage" : {"prompt_tokens":10,"completion_tokens":4}, "x":null}`, "", true},
		"JSON":              {"application/json", `{` + usage + `,` + big + `}`, "", false},
		"one line":          {eventStream, "data: {\"choices\":[]," + usage + "," + big + "}\n\n", "", false},
		"usage after a big": {eventStream, "data: {" + big + "}\n\n" + last, "data: {" + big + "}\n\n", true},
	} {
		for _, hide := range []bool{false, true} {
			want := tc.body
			if hide && tc.want != "" {
				want = tc.want
			}
			r := NewReader(OpenAI, chat, tc.mime, io.NopCloser(strings.NewReader(tc.body)), hide)
			var out bytes.Buffer
			for buf := make([]byte, 32<<10); ; {
				n, err := r.Read(buf)
				out.Write(buf[:n])
				if len(r.held) > maxHeld {
					t.Fatalf("%s: holds %d bytes", name, len(r.held))
				}
				if err != nil {
					break
				}
			}
			if out.String() != want {
				t.Errorf("%s, hide %v: %d bytes, want %d unchanged", name, hide, out.Len(), len(want))
			}
			if u, final := r.Result(); final != tc.final {
				t.Errorf("%s, hide %v: %+v, final %v", name, hide, u, final)
			}
		}
	}
}
