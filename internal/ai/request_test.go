package ai

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"testing"
)

const (
	messages  = "/v1/messages"
	chat      = "/v1/chat/completions"
	responses = "/v1/responses"
)

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		f            Format
		method, path string
		want         Endpoint
	}{
		{Anthropic, "POST", "/v1/messages", Metered},
		{Anthropic, "POST", "/v1/messages/count_tokens", Unmetered},
		{Anthropic, "GET", "/v1/models", Unmetered},
		{Anthropic, "GET", "/v1/models/claude-opus-5-6", Unmetered},
		{OpenAI, "POST", "/v1/chat/completions", Metered},
		{OpenAI, "POST", "/v1/responses", Metered},
		{OpenAI, "GET", "/v1/models", Unmetered},
		{OpenAI, "GET", "/v1/models/gpt-5.5", Unmetered},

		{Anthropic, "GET", "/v1/messages", NotAllowed},
		{Anthropic, "POST", "/v1/messages/", NotAllowed},
		{Anthropic, "POST", "/v1/messages/batches", NotAllowed},
		{Anthropic, "POST", "/v1/files", NotAllowed},
		{Anthropic, "POST", "/v1/chat/completions", NotAllowed},
		{Anthropic, "GET", "/v1/messages/count_tokens", NotAllowed},
		{Anthropic, "GET", "/v1/models/", NotAllowed},
		{Anthropic, "GET", "/v1/models/a/b", NotAllowed},
		{Anthropic, "DELETE", "/v1/models/a", NotAllowed},
		{Anthropic, "POST", "", NotAllowed},
		{OpenAI, "GET", "/v1/responses/resp_1", NotAllowed},
		{OpenAI, "POST", "/v1/responses/compact", NotAllowed},
		{OpenAI, "POST", "/v1/messages", NotAllowed},
		{OpenAI, "POST", "/v1/embeddings", NotAllowed},
		{"gemini", "POST", "/v1/messages", NotAllowed},
		{"gemini", "GET", "/v1/models", NotAllowed},
	} {
		if got := Classify(tc.f, tc.method, tc.path); got != tc.want {
			t.Errorf("%s %s %q: %v, want %v", tc.f, tc.method, tc.path, got, tc.want)
		}
	}
}

func parse(t *testing.T, f Format, path, body string) Request {
	t.Helper()
	r, err := ParseRequest(f, path, []byte(body))
	if err != nil {
		t.Fatalf("%.80s: %v", body, err)
	}
	return r
}

func TestParseRequest(t *testing.T) {
	for _, tc := range []struct {
		f          Format
		path, body string
		stream     bool
		max        int64
	}{
		{Anthropic, messages, `{"max_tokens": 1024, "stream": true}`, true, 1024},
		{Anthropic, messages, `{"max_tokens": 1024, "stream": false, "n": 3}`, false, 1024},
		{Anthropic, messages, `{}`, false, 0},
		{OpenAI, chat, `{"max_tokens": 100}`, false, 100},
		{OpenAI, chat, `{"max_tokens": 100, "max_completion_tokens": 200, "n": 3}`, false, 600},
		{OpenAI, chat, `{"max_completion_tokens": null, "max_tokens": 100, "n": null}`, false, 100},
		{OpenAI, chat, `{"max_tokens": 9000000000000000000, "n": 9}`, false, math.MaxInt64},
		{OpenAI, chat, `{"max_tokens": 1e3}`, false, 1000},
		{OpenAI, chat, `{"max_tokens": 1e300}`, false, math.MaxInt64},
		{OpenAI, chat, `{"max_tokens": -5, "n": -1}`, false, 0},
		{OpenAI, chat, `{"max_tokens": "many"}`, false, 0},
		{OpenAI, responses, `{"max_output_tokens": 300, "max_tokens": 9, "background": false, "stream": true}`, true, 300},
		{OpenAI, responses, `{"background": null, "stream": null}`, false, 0},
	} {
		r := parse(t, tc.f, tc.path, tc.body)
		if r.Stream != tc.stream || r.MaxOutput != tc.max {
			t.Errorf("%s: stream %v, max %d; want %v, %d", tc.body, r.Stream, r.MaxOutput, tc.stream, tc.max)
		}
	}
}

func TestParseRequestErrors(t *testing.T) {
	const secret = "my secret prompt"
	for name, tc := range map[string]struct {
		body string
		want error
	}{
		"empty":           {``, ErrNotObject},
		"array":           {`[{"a":1}]`, ErrNotObject},
		"number":          {`5`, ErrNotObject},
		"null":            {`null`, ErrNotObject},
		"cut off":         {`{"input": "` + secret, ErrNotObject},
		"broken":          {`{"input": ` + secret + `}`, ErrNotObject},
		"two documents":   {`{} {}`, ErrNotObject},
		"background":      {`{"background": true}`, ErrBackground},
		"background as 1": {`{"background": 1}`, ErrBackground}, // some servers would take it
		// Which of the two counts differs between parsers: a way around the check.
		"background twice":    {`{"background": true, "background": false}`, ErrNotObject},
		"in another spelling": {`{"Background": true}`, ErrNotObject}, // Go servers read it
	} {
		_, err := ParseRequest(OpenAI, responses, []byte(tc.body))
		if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	parse(t, OpenAI, chat, `{"background": true}`) // no such field there
	for name, opts := range map[string]string{
		"not an object": `7`,
		"twice":         `{"include_usage": true, "include_usage": false}`,
		"huge":          `{"x": "` + strings.Repeat("a", 5000) + `"}`,
	} {
		if _, err := ParseRequest(OpenAI, chat, []byte(`{"stream": true, "stream_options": `+opts+`}`)); !errors.Is(err, ErrNotObject) {
			t.Errorf("stream_options %s: %v", name, err)
		}
	}
}

func TestEstimatedInput(t *testing.T) {
	image := strings.Repeat("iVBORw0KGgo", 2<<20/11)
	text := strings.Repeat("four", 1000)
	for name, tc := range map[string]struct {
		body     string
		min, max int64
	}{
		"text":            {`{"messages":[{"role":"user","content":"` + text + `"}]}`, 1000, 1020},
		"text in blocks":  {`{"messages":[{"role":"user","content":[{"type":"text","text":"` + text + `"}]}]}`, 1000, 1030},
		"escaped text":    {`{"input":"` + strings.Repeat(`\u00e9\n`, 1000) + `"}`, 750, 760}, // 3 bytes each
		"tools count":     {`{"tools":[{"name":"f","input_schema":{"properties":{"` + text + `":{}}}}]}`, 1000, 1030},
		"anthropic image": {`{"messages":[{"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + image + `"}}]}]}`, 1600, 1650},
		"two images":      {`{"a":[{"data":"` + image + `"},{"file_data":"` + image + `"}]}`, 3200, 3220},
		"data URL":        {`{"image_url":{"url":"data:image/png;base64,` + image + `"}}`, 1600, 1620},
		"short data":      {`{"data":"abcdefgh"}`, 2, 4},
		// Anthropic's plain-text documents are in "data" too.
		"text as data":                {`{"source":{"type":"text","data":"` + strings.Repeat("some words ", 1000) + `"}}`, 2750, 2770},
		"text as data without spaces": {`{"source":{"data":"` + strings.Repeat("限流", 1000) + `"}}`, 1500, 1510},
		"text as a data URL":          {`{"input":"data:` + strings.Repeat(`word\n`, 1000) + `"}`, 1250, 1260},
		"text after a comma":          {`{"url":"data:;base64,` + strings.Repeat(`word\n`, 1000) + `"}`, 1250, 1260},
		"data URL as text":            {`{"text":"data:;base64,` + strings.Repeat(`word`, 1000) + `"}`, 1000, 1010},
		"a list called data":          {`{"data":["` + strings.Repeat(`word`, 1000) + `"]}`, 1000, 1010},
		"numbers":                     {`{"enum":[` + strings.Repeat(`1234567,`, 1000) + `1]}`, 1750, 1760},
		"literals and brackets":       {`{"x":[` + strings.Repeat(`[true],`, 1000) + `1]}`, 1500, 1510},
		"no text":                     {`{}`, 0, 0},
	} {
		if n := parse(t, Anthropic, messages, tc.body).EstimatedInput; n < tc.min || n > tc.max {
			t.Errorf("%s: %d tokens, want %d to %d", name, n, tc.min, tc.max)
		}
	}
}

func TestParseRequestKeepsBody(t *testing.T) {
	const rest = `"seed": 12345678901234567890, "x_new" : {"b":1.0,"a":[ ]}, "messages":[{"content":"<é\u00e9>"}]`
	for name, tc := range map[string]struct {
		f    Format
		path string
		body string
		want string // "" = unchanged
		hide bool
	}{
		"anthropic":     {Anthropic, messages, `{"stream":true, ` + rest + `}`, "", false},
		"responses":     {OpenAI, responses, `{"stream":true, ` + rest + `}`, "", false},
		"not streamed":  {OpenAI, chat, `{"stream":false, ` + rest + ` }`, "", false},
		"asked for it":  {OpenAI, chat, `{"stream":true, "stream_options": {"include_usage": true}, ` + rest + `}`, "", false},
		"no options":    {OpenAI, chat, ` {"stream":true, ` + rest + ` }`, ` {"stream_options":{"include_usage":true},"stream":true, ` + rest + ` }`, true},
		"null options":  {OpenAI, chat, `{"stream":true, "stream_options" : null, ` + rest + `}`, `{"stream":true, "stream_options" : {"include_usage":true}, ` + rest + `}`, true},
		"refused it":    {OpenAI, chat, `{"stream_options": {"include_usage": false}, "stream":true}`, `{"stream_options": {"include_usage":true}, "stream":true}`, true},
		"other options": {OpenAI, chat, `{"stream":true,"stream_options":{"include_obfuscation":false}}`, `{"stream":true,"stream_options":{"include_obfuscation":false,"include_usage":true}}`, true},
		// A server may read these as false. Then there would be no usage.
		"asked with 0":     {OpenAI, chat, `{"stream":true,"stream_options":{"include_usage":0}}`, `{"stream":true,"stream_options":{"include_usage":true}}`, true},
		"asked with false": {OpenAI, chat, `{"stream":true,"stream_options":{"Include_Usage":"false"}}`, `{"stream":true,"stream_options":{"include_usage":true}}`, true},
	} {
		r := parse(t, tc.f, tc.path, tc.body)
		want := tc.want
		if want == "" {
			want = tc.body
		}
		if string(r.Body) != want || r.HideUsage != tc.hide {
			t.Errorf("%s: hide %v, body\n%s\nwant %v\n%s", name, r.HideUsage, r.Body, tc.hide, want)
		}
		if !json.Valid(r.Body) {
			t.Errorf("%s: the body isn't valid JSON", name)
		}
	}
}

// One request must not keep a CPU busy for seconds.
func TestParseRequestHugeBody(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"stream":true,"x":{"a":1`)
	for i := 0; b.Len() < 8<<20; i++ {
		b.WriteString(`,"` + strconv.Itoa(i) + `":1`)
	}
	b.WriteString(`}}`)
	body := []byte(b.String())
	if n := testing.AllocsPerRun(1, func() { _, _ = ParseRequest(OpenAI, chat, body) }); n > 1000 {
		t.Errorf("%v allocations", n)
	}
}
