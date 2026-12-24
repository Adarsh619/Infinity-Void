package ai

import (
	"bytes"
	"encoding/json"
	"testing"
)

func FuzzReader(f *testing.F) {
	for i, a := range answers {
		b := file(f, a.file)
		f.Add(b[max(0, len(b)-700):], uint8(i), uint16(7), i%2 == 0) // long seeds take the time for minimizing
	}
	f.Add([]byte("data: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":9,\"output_tokens\":1}}}\n\ndata: {\"type\":\"message_stop\"}\n\n"), uint8(1), uint16(5), false)
	f.Add([]byte("data: {\"choices\":[],\"usage\":{}}\r\n\r\n\n\ndata"), uint8(3), uint16(1), true)
	f.Fuzz(func(t *testing.T, b []byte, which uint8, size uint16, hide bool) {
		a := answers[int(which)%len(answers)]
		got, r := read(t, a.f, a.path, a.mime, b, hide, int(size)+1)
		if !hide && !bytes.Equal(got, b) {
			t.Fatal("the bytes were changed")
		}
		whole, w := read(t, a.f, a.path, a.mime, b, hide, len(b)+1)
		u, final := r.Result()
		if wu, wfinal := w.Result(); !bytes.Equal(got, whole) || u != wu || final != wfinal {
			t.Fatalf("reads of %d: %+v %v, in one read: %+v %v", int(size)+1, u, final, wu, wfinal)
		}
		if len(got) > len(b) || u.Input < 0 || u.Output < 0 || u.CacheRead < 0 || u.CacheWrite < 0 {
			t.Fatalf("%d bytes from %d, %+v", len(got), len(b), u)
		}
	})
}

func FuzzParseRequest(f *testing.F) {
	for _, s := range []string{
		`{"model":"m","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		`{"stream":true,"stream_options":{"include_usage":false,"x":[1]},"n":2}`,
		` {"stream":1,"stream_options":null,"data":"\ud83d\ude00"} `, `{}`, `[]`, `{"a":`,
	} {
		f.Add([]byte(s), uint8(0))
		f.Add([]byte(s), uint8(1))
	}
	f.Fuzz(func(t *testing.T, b []byte, which uint8) {
		e := []struct {
			f    Format
			path string
		}{{Anthropic, messages}, {OpenAI, chat}, {OpenAI, responses}}[which%3]
		before := bytes.Clone(b)
		r, err := ParseRequest(e.f, e.path, b)
		if !bytes.Equal(b, before) {
			t.Fatal("the caller's bytes were changed")
		}
		if err != nil {
			return
		}
		if !json.Valid(r.Body) || r.EstimatedInput < 0 || r.MaxOutput < 0 {
			t.Fatalf("%+v", r)
		}
		if again, err := ParseRequest(e.f, e.path, r.Body); err != nil || !bytes.Equal(again.Body, r.Body) || again.HideUsage {
			t.Fatalf("a second time: %+v, %v", again, err)
		}
	})
}
