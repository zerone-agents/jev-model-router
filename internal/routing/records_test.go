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
		{"reminder-only latest user", `{"messages":[{"role":"user","content":"latest query"},{"role":"user","content":"<system-reminder>metadata</system-reminder>"}]}`, "latest query"},
		{"consecutive reminders retain latest query", `{"messages":[{"role":"user","content":"old query"},{"role":"assistant","content":"old answer"},{"role":"user","content":"latest query"},{"role":"user","content":"<system-reminder>first reminder</system-reminder>"},{"role":"user","content":" \n<system-reminder>outer<system-reminder>nested</system-reminder>reminder</system-reminder>\t"}]}`, "latest query"},
		{"reminder-only text parts", `{"messages":[{"role":"user","content":"latest query"},{"role":"user","content":[{"type":"text","text":"<system-reminder>metadata"},{"type":"text","text":"more metadata</system-reminder>"}]}]}`, "latest query"},
		{"tool result continuation", `{"messages":[{"role":"user","content":"latest query"},{"role":"assistant","tool_calls":[{"id":"c","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","content":"secret tool output"}]}]}`, "latest query"},
		{"tool results and reminder", `{"messages":[{"role":"user","content":"latest query"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":[{"type":"text","text":"secret output"},{"type":"image","source":{"data":"secret image"}}]},{"type":"text","text":"<system-reminder>metadata</system-reminder>"},{"type":"tool_result","tool_use_id":"b","content":"more secret output"}]}]}`, "latest query"},
		{"tool result with new query", `{"messages":[{"role":"user","content":"old query"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"secret output"},{"type":"text","text":"Actually, do this instead."}]}]}`, "Actually, do this instead."},
		{"only protocol messages", `{"messages":[{"role":"assistant","content":"not a user query"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"secret output"}]},{"role":"user","content":"<system-reminder>metadata</system-reminder>"}]}`, ""},
		{"image and reminder stop fallback", `{"messages":[{"role":"user","content":"old query"},{"role":"user","content":[{"type":"text","text":"<system-reminder>metadata</system-reminder>"},{"type":"image_url","image_url":{"url":"https://secret"}}]}]}`, ""},
		{"native image and tool result stop fallback", `{"messages":[{"role":"user","content":"old query"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"secret output"},{"type":"image","source":{"data":"secret image"}}]},{"role":"user","content":"<system-reminder>metadata</system-reminder>"}]}`, ""},
		{"unknown block stops fallback", `{"messages":[{"role":"user","content":"old query"},{"role":"user","content":[{"type":"unknown","text":"secret"},{"type":"text","text":"<system-reminder>metadata</system-reminder>"}]}]}`, ""},
		{"empty user stops fallback", `{"messages":[{"role":"user","content":"old query"},{"role":"user","content":" \n\t\u0000"},{"role":"user","content":"<system-reminder>metadata</system-reminder>"}]}`, ""},
		{"null user stops fallback", `{"messages":[{"role":"user","content":"old query"},{"role":"user","content":null}]}`, ""},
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
	req := Request{Messages: []Message{{Role: "user", Content: content}, {Role: "user", Content: json.RawMessage(`"<system-reminder>current todos</system-reminder>"`)}}}
	before, _ := json.Marshal(req)
	got := RequestSummary(req)
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) != 500 || got != string([]rune(text)[:500]) {
		t.Fatalf("bad truncation: %q", got)
	}
	after, _ := json.Marshal(req)
	if string(before) != string(after) {
		t.Fatal("summary extraction changed the original request")
	}
}
