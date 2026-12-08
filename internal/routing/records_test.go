package routing

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

type failedSink struct{}

func (failedSink) Append(context.Context, Record) error { return errors.New("SECRET") }
func TestRecorderDegraded(t *testing.T) {
	r := Recorder{Sink: failedSink{}, Timeout: time.Millisecond}
	r.Save(Record{})
	if !r.Degraded() {
		t.Fatal("silent failure")
	}
}

func TestRequestSummary(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"latest user", `{"messages":[{"role":"user","content":"old"},{"role":"user","content":"  新请求\n hello\tworld  "},{"role":"tool","content":"secret tool output"}]}`, "新请求 hello world"},
		{"text parts", `{"messages":[{"role":"system","content":"secret"},{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://secret"}},{"type":"text","text":"one "},{"type":"text","text":" two"}]}]}`, "one two"},
		{"no text", `{"messages":[{"role":"user","content":"old"},{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://secret"}}]}]}`, ""},
		{"no user", `{"messages":[{"role":"assistant","content":"secret"}]}`, ""},
		{"reminder before query", `{"messages":[{"role":"user","content":"old query"},{"role":"user","content":"<system-reminder>Environment context\nDo not show this.</system-reminder>\nFix the latest bug."}]}`, "Fix the latest bug."},
		{"reminders between and after text", `{"messages":[{"role":"user","content":"Please<system-reminder>metadata</system-reminder>continue.<system-reminder>more metadata</system-reminder>"}]}`, "Please continue."},
		{"nested reminders", `{"messages":[{"role":"user","content":"<system-reminder>outer<system-reminder>inner</system-reminder>still outer</system-reminder>可以"}]}`, "可以"},
		{"reminder across text parts", `{"messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>metadata"},{"type":"text","text":"more metadata</system-reminder>"},{"type":"text","text":"最新请求"}]}]}`, "最新请求"},
		{"reminder-only latest user", `{"messages":[{"role":"user","content":"old query"},{"role":"user","content":"<system-reminder>metadata</system-reminder>"}]}`, ""},
		{"literal unmatched opening", `{"messages":[{"role":"user","content":"Explain <system-reminder> please."}]}`, "Explain <system-reminder> please."},
		{"literal unmatched closing", `{"messages":[{"role":"user","content":"Explain </system-reminder> please."}]}`, "Explain </system-reminder> please."},
		{"unclosed outer reminder", `{"messages":[{"role":"user","content":"<system-reminder>outer<system-reminder>inner</system-reminder> user text"}]}`, "<system-reminder>outer<system-reminder>inner</system-reminder> user text"},
		{"complete then unmatched opening", `{"messages":[{"role":"user","content":"<system-reminder>metadata</system-reminder> Explain <system-reminder> please."}]}`, "Explain <system-reminder> please."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req Request
			if err := json.Unmarshal([]byte(tc.body), &req); err != nil {
				t.Fatal(err)
			}
			if got := RequestSummary(req); got != tc.want {
				t.Fatalf("%q != %q", got, tc.want)
			}
		})
	}
	text := strings.Repeat("中文😀", 200)
	content, _ := json.Marshal("<system-reminder>" + strings.Repeat("metadata", 1000) + "</system-reminder>" + text)
	got := RequestSummary(Request{Messages: []Message{{Role: "user", Content: content}}})
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) != 500 || got != string([]rune(text)[:500]) {
		t.Fatalf("bad truncation: %q", got)
	}
}
