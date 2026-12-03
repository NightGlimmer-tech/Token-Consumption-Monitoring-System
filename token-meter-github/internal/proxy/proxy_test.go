package proxy

import "testing"

func TestJoinURL(t *testing.T) {
	got := joinURL("https://api.deepseek.com/v1/", "/token-meter/v1/chat/completions", "/token-meter")
	want := "https://api.deepseek.com/v1/chat/completions"
	if got != want {
		t.Fatalf("got %s", got)
	}
}

func TestPrepareBodyInjectsUsage(t *testing.T) {
	in := []byte(`{"model":"deepseek-chat","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	model, out, stream := prepareBody(in)
	if model != "deepseek-chat" || !stream {
		t.Fatalf("model=%s stream=%v", model, stream)
	}
	if string(out) == string(in) {
		t.Fatal("stream_options was not injected")
	}
}
