package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/zerone-agents/jev-model-router/internal/provider"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

var ends = [...]int{0, 16, 64, 256, 384, 512}

type fixture struct {
	ID, Seed, Batch, Bytes int
	Class                  string
	Tools, Priority        bool
}

func fixtureFor(i int, limit int64) fixture {
	batch := 1
	for i >= ends[batch] {
		batch++
	}
	priority := batch >= 3 && i-ends[batch-1] < 64
	target := []int64{3000, 18000, 75000, 140000}[(i/2)%4]
	tools := i%2 == 1
	if priority {
		tools = true
		target = limit * int64(91+i%8) / 100
	}
	target = min(target, limit*98/100)
	return fixture{ID: i, Seed: 400000 + i, Batch: batch, Bytes: int(target * 4), Tools: tools, Priority: priority, Class: classes[(i/8+i)%4]}
}

func (f fixture) body(protocol, model string) ([]byte, routing.ContextEstimate, error) {
	r := request(model, synthetic(f.Class, uint64(f.Seed), f.Bytes))
	params := json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}`)
	var calls []routing.ToolCall
	if f.Tools {
		count := 1 + f.Seed%2
		for i := range count {
			id := fmt.Sprintf("call_%d", i)
			name := fmt.Sprintf("lookup_%d", i)
			r.Tools = append(r.Tools, routing.Tool{Type: "function", Function: routing.Function{Name: name, Parameters: params}})
			calls = append(calls, routing.ToolCall{ID: id, Type: "function", Function: routing.CallFunction{Name: name, Arguments: `{"id":1}`}})
		}
	}
	if protocol == "chat" {
		if f.Tools {
			r.Messages = append(r.Messages, routing.Message{Role: "assistant", ToolCalls: calls})
			for _, c := range calls {
				r.Messages = append(r.Messages, routing.Message{Role: "tool", ToolCallID: c.ID, Content: json.RawMessage(`"Resolved. Reply OK."`)})
			}
		}
		raw, err := json.Marshal(r)
		if err != nil || json.Unmarshal(raw, &r) != nil || routing.ValidateRequest(r) != nil {
			return nil, routing.ContextEstimate{}, errors.New("invalid Chat fixture")
		}
		e, err := routing.EstimateRequestContext(r)
		return raw, e, err
	}
	type object = map[string]any
	msgs := []object{{"role": "user", "content": r.Messages[0].Content}}
	doc := object{"model": model, "max_tokens": 32}
	if f.Tools {
		var defs, uses, results []object
		for _, c := range calls {
			defs = append(defs, object{"name": c.Function.Name, "input_schema": params})
			uses = append(uses, object{"type": "tool_use", "id": c.ID, "name": c.Function.Name, "input": json.RawMessage(c.Function.Arguments)})
			results = append(results, object{"type": "tool_result", "tool_use_id": c.ID, "content": "Resolved. Reply OK."})
		}
		doc["tools"] = defs
		msgs = append(msgs, object{"role": "assistant", "content": uses}, object{"role": "user", "content": results})
	}
	doc["messages"] = msgs
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, routing.ContextEstimate{}, err
	}
	p, err := provider.PrepareMessages(raw)
	if err != nil {
		return nil, routing.ContextEstimate{}, errors.New("invalid Messages fixture")
	}
	e, _, err := p.Estimate(routing.Target{})
	return raw, e, err
}
