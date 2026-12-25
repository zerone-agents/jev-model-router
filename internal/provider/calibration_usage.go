package provider

import (
	"bytes"
	"encoding/json"
	"io"
	"math"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

// Check the original fields before SDK zero filling and cumulative aggregation.
// Invalid evidence must never change the response presented to the caller.
type chatEvidence struct {
	input   int64
	invalid bool
}

func (e *chatEvidence) observe(raw any) {
	d := json.NewDecoder(bytes.NewReader(sdkBody(raw)))
	for {
		var frame struct {
			Usage *struct {
				Input   *int64                     `json:"prompt_tokens"`
				Output  *int64                     `json:"completion_tokens"`
				Total   *int64                     `json:"total_tokens"`
				Details map[string]json.RawMessage `json:"prompt_tokens_details"`
			}
		}
		err := d.Decode(&frame)
		if err == io.EOF {
			return
		}
		if err != nil {
			e.invalid = true
			return
		}
		u := frame.Usage
		if u == nil {
			continue
		}
		if u.Input == nil || u.Output == nil || u.Total == nil || *u.Input <= 0 || *u.Output < 0 || *u.Input > math.MaxInt64-*u.Output || *u.Total != *u.Input+*u.Output || e.input != 0 && e.input != *u.Input {
			e.invalid = true
			return
		}
		e.input = *u.Input
		remaining := e.input
		for _, keys := range [][2]string{{"cached_tokens", "cached_read_tokens"}, {"cache_write_tokens", "cached_write_tokens"}} {
			var count *int64
			for _, key := range keys {
				if v, ok := u.Details[key]; ok {
					var n *int64
					if json.Unmarshal(v, &n) != nil || n == nil || *n < 0 || *n > remaining || count != nil && *count != *n {
						e.invalid = true
						return
					}
					count = n
				}
			}
			if count != nil {
				remaining -= *count
			}
		}
	}
}

func (e *chatEvidence) mark(u *routing.Usage) {
	if u != nil {
		u.Unverified = e.invalid || e.input == 0 || e.input != u.InputTokens
	}
}
