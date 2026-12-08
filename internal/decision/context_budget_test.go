package decision

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

type contextProjection struct {
	Current []contextMessage `json:"current_request"`
	History []contextMessage `json:"relevant_history"`
	Omitted bool             `json:"history_omitted"`
	Trimmed bool             `json:"content_truncated"`
}

type contextMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  []struct {
		ID string `json:"id"`
	} `json:"tool_calls"`
}

func contextText(role, text string) routing.Message {
	content, _ := json.Marshal(text)
	return routing.Message{Role: role, Content: content}
}

func contextTools(prefix string, count int) []routing.Message {
	var messages []routing.Message
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("%s-%03d", prefix, i)
		messages = append(messages,
			routing.Message{Role: "assistant", ToolCalls: []routing.ToolCall{{
				ID: id, Type: "function", Function: routing.CallFunction{Name: "Read", Arguments: `{"hidden":"ARGUMENT_SENTINEL"}`},
			}}},
			routing.Message{Role: "tool", ToolCallID: id, Content: json.RawMessage(`"RESULT_SENTINEL"`)},
		)
	}
	return messages
}

func buildContextProjection(t *testing.T, in routing.DecisionInput, budget BudgetPolicy) (contextProjection, []byte) {
	t.Helper()
	before, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	body, err := BuildState(in, budget)
	if err != nil {
		t.Fatal(err)
	}
	after, err := json.Marshal(in)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("decision projection changed generation input: %v", err)
	}
	questions, err := json.Marshal(question(in))
	if err != nil {
		t.Fatal(err)
	}
	if len(body)+len(questions)+512 > budget.MaxBytes {
		t.Fatalf("decision payload exceeds budget: state=%d questions=%d reserve=512 budget=%d", len(body), len(questions), budget.MaxBytes)
	}
	if bytes.Contains(body, []byte("ARGUMENT_SENTINEL")) || bytes.Contains(body, []byte("RESULT_SENTINEL")) {
		t.Fatal("decision context contains tool payloads")
	}
	var projected contextProjection
	if err := json.Unmarshal(body, &projected); err != nil {
		t.Fatal(err)
	}
	assertContextToolPairs(t, projected.History)
	return projected, body
}

func assertContextToolPairs(t *testing.T, messages []contextMessage) {
	t.Helper()
	pending := map[string]bool{}
	for _, message := range messages {
		for _, call := range message.ToolCalls {
			if _, exists := pending[call.ID]; exists {
				t.Fatalf("duplicate projected tool call %q", call.ID)
			}
			pending[call.ID] = false
		}
		if message.Role == "tool" {
			completed, exists := pending[message.ToolCallID]
			if !exists || completed {
				t.Fatalf("unpaired or duplicate tool result %q", message.ToolCallID)
			}
			pending[message.ToolCallID] = true
		}
	}
	for id, completed := range pending {
		if !completed {
			t.Fatalf("projected call %q lost its result", id)
		}
	}
}

func TestDecisionContextPreservesPreviousAnswerForConsent(t *testing.T) {
	previousQuestion := "Derive the safety invariants for the distributed consensus algorithm."
	previousAnswer := strings.Repeat("x", 1700) + " REQUIRE_FORMAL_PROOF " + strings.Repeat("y", 1700)
	for _, current := range []string{"可以", "好啊", "Yes, continue."} {
		t.Run(current, func(t *testing.T) {
			in := input()
			in.Request.Messages = []routing.Message{
				contextText("user", previousQuestion), contextText("assistant", previousAnswer), contextText("user", current),
			}
			got, _ := buildContextProjection(t, in, DefaultBudget())
			if len(got.Current) != 1 || !bytes.Equal(got.Current[0].Content, in.Request.Messages[2].Content) ||
				len(got.History) != 2 || !bytes.Equal(got.History[0].Content, in.Request.Messages[0].Content) ||
				!bytes.Equal(got.History[1].Content, in.Request.Messages[1].Content) || got.Omitted || got.Trimmed {
				t.Fatalf("previous QA must remain complete when it fits; history messages=%d omitted=%t truncated=%t", len(got.History), got.Omitted, got.Trimmed)
			}
		})
	}
}

func TestDecisionContextPreservesToolHeavyPreviousTurn(t *testing.T) {
	in := input()
	in.Request.Messages = []routing.Message{contextText("user", "PREVIOUS_QUESTION: Analyze consensus safety.")}
	in.Request.Messages = append(in.Request.Messages, contextTools("previous", 23)...)
	in.Request.Messages = append(in.Request.Messages,
		contextText("assistant", "REQUIRE_FORMAL_PROOF: Shall I derive the invariants?"), contextText("user", "可以"),
	)
	got, _ := buildContextProjection(t, in, DefaultBudget())
	if len(got.History) != 48 || got.Omitted || got.Trimmed {
		t.Fatalf("a fitting tool-heavy previous turn was reduced: messages=%d omitted=%t truncated=%t", len(got.History), got.Omitted, got.Trimmed)
	}
	if !bytes.Equal(got.History[0].Content, in.Request.Messages[0].Content) ||
		!bytes.Equal(got.History[47].Content, in.Request.Messages[47].Content) {
		t.Fatal("previous question or final answer was lost")
	}
	for i := 0; i < 23; i++ {
		wantID := fmt.Sprintf("previous-%03d", i)
		call, result := got.History[1+2*i], got.History[2+2*i]
		if len(call.ToolCalls) != 1 || call.ToolCalls[0].ID != wantID || result.ToolCallID != wantID {
			t.Fatalf("previous tool pair %d changed order or identity", i)
		}
	}
}

func TestDecisionContextReservesPreviousQAWithLongCurrentRequest(t *testing.T) {
	in := input()
	in.Request.Messages = []routing.Message{contextText("user", "OLDER_TASK")}
	in.Request.Messages = append(in.Request.Messages, contextTools("older", 500)...)
	in.Request.Messages = append(in.Request.Messages,
		contextText("user", "PREVIOUS_QUESTION: Explain the two phase commit failure mode."),
		contextText("assistant", "PREVIOUS_ANSWER: Shall I construct a failure trace and prove recovery?"),
		contextText("user", "CURRENT_HEAD"+strings.Repeat("中🙂\"\n", 20000)+"CURRENT_TAIL"),
	)
	got, _ := buildContextProjection(t, in, DefaultBudget())
	if len(got.Current) != 1 || !bytes.Contains(got.Current[0].Content, []byte("CURRENT_HEAD")) ||
		!bytes.Contains(got.Current[0].Content, []byte("CURRENT_TAIL")) || !got.Trimmed || !got.Omitted {
		t.Fatal("current task must retain both ends while old history is omitted")
	}
	if len(got.History) != 2 || !bytes.Equal(got.History[0].Content, in.Request.Messages[len(in.Request.Messages)-3].Content) ||
		!bytes.Equal(got.History[1].Content, in.Request.Messages[len(in.Request.Messages)-2].Content) {
		t.Fatal("long current task displaced the short previous QA")
	}
}

func TestDecisionContextPrioritizesCurrentToolContinuation(t *testing.T) {
	in := input()
	in.Request.Messages = []routing.Message{contextText("user", "OLDER_TASK")}
	in.Request.Messages = append(in.Request.Messages, contextTools("older", 500)...)
	in.Request.Messages = append(in.Request.Messages, contextText("user", "CURRENT_TASK: Continue the implementation after reading the files."))
	in.Request.Messages = append(in.Request.Messages, contextTools("current", 23)...)
	got, _ := buildContextProjection(t, in, DefaultBudget())
	if len(got.Current) != 1 || !bytes.Contains(got.Current[0].Content, []byte("CURRENT_TASK")) || len(got.History) != 46 || !got.Omitted {
		t.Fatalf("current continuation displaced by older metadata: current=%d history=%d omitted=%t", len(got.Current), len(got.History), got.Omitted)
	}
	for i := 0; i < 23; i++ {
		wantID := fmt.Sprintf("current-%03d", i)
		call, result := got.History[2*i], got.History[2*i+1]
		if len(call.ToolCalls) != 1 || call.ToolCalls[0].ID != wantID || result.ToolCallID != wantID {
			t.Fatalf("current tool pair %d changed order or identity", i)
		}
	}
}

func TestDecisionContextBoundsSerializedProjection(t *testing.T) {
	for _, maxBytes := range []int{4000, 9000, DefaultMaxBytes} {
		for _, effort := range []bool{false, true} {
			t.Run(fmt.Sprintf("bytes=%d/effort=%t", maxBytes, effort), func(t *testing.T) {
				in := input()
				in.SelectEffort = effort
				in.Request.Messages = []routing.Message{
					contextText("system", "Keep the output in plain English."),
					contextText("user", "OLD_TASK"+strings.Repeat("q", 8000)),
					contextText("assistant", "OLD_ANSWER"+strings.Repeat("a", 8000)),
					contextText("user", "PREVIOUS_QUESTION"),
					contextText("assistant", "ANSWER_HEAD"+strings.Repeat("中🙂\"\n<>&", 8000)+"ANSWER_TAIL"),
					contextText("user", "CURRENT_HEAD"+strings.Repeat("中🙂\"\n<>&", 8000)+"CURRENT_TAIL"),
				}
				budget := DefaultBudget()
				budget.MaxBytes = maxBytes
				got, body := buildContextProjection(t, in, budget)
				for _, want := range []string{"CURRENT_HEAD", "CURRENT_TAIL", "PREVIOUS_QUESTION", "ANSWER_HEAD", "ANSWER_TAIL"} {
					if !bytes.Contains(body, []byte(want)) {
						t.Fatalf("priority context lost %s", want)
					}
				}
				if !got.Trimmed {
					t.Fatal("oversized context was not marked truncated")
				}
			})
		}
	}
}

func TestDecisionContextDropsOversizedOptionalToolMetadata(t *testing.T) {
	in := input()
	in.Request.Messages = []routing.Message{contextText("user", "PREVIOUS_QUESTION")}
	in.Request.Messages = append(in.Request.Messages, contextTools("oversized", 500)...)
	in.Request.Messages = append(in.Request.Messages,
		contextText("assistant", "PREVIOUS_ANSWER"), contextText("user", "CURRENT_TASK"),
	)
	got, _ := buildContextProjection(t, in, DefaultBudget())
	if len(got.Current) != 1 || !bytes.Equal(got.Current[0].Content, in.Request.Messages[len(in.Request.Messages)-1].Content) ||
		len(got.History) != 0 || !got.Omitted {
		t.Fatal("unfittable optional group must be dropped as a whole without losing the current task")
	}
}

func TestDecisionContextRetainsPreviousQAWhenCurrentToolMetadataDoesNotFit(t *testing.T) {
	in := input()
	in.Request.Messages = []routing.Message{
		contextText("user", "PREVIOUS_QUESTION: Explain the distributed transaction failure."),
		contextText("assistant", "PREVIOUS_ANSWER: Shall I derive a recovery procedure?"),
		contextText("user", "可以"),
	}
	in.Request.Messages = append(in.Request.Messages, contextTools("oversized-current", 500)...)
	got, _ := buildContextProjection(t, in, DefaultBudget())
	if len(got.Current) != 1 || !bytes.Equal(got.Current[0].Content, in.Request.Messages[2].Content) {
		t.Fatal("oversized continuation changed the current user request")
	}
	if len(got.History) != 2 || !bytes.Equal(got.History[0].Content, in.Request.Messages[0].Content) ||
		!bytes.Equal(got.History[1].Content, in.Request.Messages[1].Content) || !got.Omitted {
		t.Fatal("oversized current tool metadata must not discard a fitting previous QA")
	}
}
