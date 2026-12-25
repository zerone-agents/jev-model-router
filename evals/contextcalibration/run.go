// Command contextcalibration collects explicitly authorized synthetic evidence.
// It never writes model configuration or tunes a factor on holdout observations.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zerone-agents/jev-model-router/internal/routing"
)

type sample struct {
	ID, Class, Text string
	Seed            uint64
	Reserve         int64
}
type measurement struct {
	ID        string `json:"id"`
	Class     string `json:"class"`
	Seed      uint64 `json:"seed"`
	TextBytes int    `json:"text_bytes"`
	SHA256    string `json:"sha256"`
	BaseInput int64  `json:"base_input"`
	Usage     *int64 `json:"input_usage,omitempty"`
	Reserve   int64  `json:"simulated_reserve"`
	Status    int    `json:"http_status"`
	Outcome   string `json:"outcome"`
}
type report struct {
	Factor           int64 `json:"factor_bps"`
	Inputs           int   `json:"verified_inputs"`
	Failed           int   `json:"unverified_inputs"`
	Underestimated   int   `json:"underestimated_inputs"`
	VerifiedFit      int   `json:"verified_fitting"`
	NearLimitFit     int   `json:"verified_near_limit_fitting"`
	VerifiedOverflow int   `json:"verified_overflow"`
	FalseExcluded    int   `json:"false_exclusions"`
	FalseAdmitted    int   `json:"false_admissions"`
	FallbackEligible int   `json:"sole_candidate_fallback_simulations"`
	FallbackCalls    int   `json:"live_auto_fallback_calls"`
	Accepted         bool  `json:"accepted"`
}

func request(model, text string) routing.Request {
	// Each block is far below the schema's Unicode-character limit. Preserve
	// every byte and rune; the production estimator sees this exact wire shape.
	var blocks []map[string]string
	for len(text) > 0 {
		end := min(len(text), 262144)
		for end < len(text) && !utf8.RuneStart(text[end]) {
			end--
		}
		blocks = append(blocks, map[string]string{"type": "text", "text": text[:end]})
		text = text[end:]
	}
	if len(blocks) == 0 {
		blocks = append(blocks, map[string]string{"type": "text", "text": ""})
	}
	content, _ := json.Marshal(blocks)
	return routing.Request{Model: model, Messages: []routing.Message{{Role: "user", Content: content}}, Options: map[string]json.RawMessage{"max_completion_tokens": json.RawMessage(`32`)}}
}

func measure(ctx context.Context, client *http.Client, base, token, model string, s sample) measurement {
	r := request(model, s.Text)
	e, _ := routing.EstimateRequestContext(r)
	hash := sha256.Sum256([]byte(s.Text))
	out := measurement{ID: s.ID, Class: s.Class, Seed: s.Seed, TextBytes: len(s.Text), SHA256: hex.EncodeToString(hash[:]), BaseInput: e.InputTokens, Reserve: s.Reserve, Outcome: "request_failed"}
	if model == "auto" || model == "" || routing.ValidateRequest(r) != nil {
		out.Outcome = "invalid_measurement_request"
		return out
	}
	body, _ := json.Marshal(r)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return out
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	response, err := client.Do(req)
	if err != nil {
		return out
	}
	defer response.Body.Close()
	out.Status = response.StatusCode
	if out.Status != 200 {
		out.Outcome = "http_error"
		return out
	}
	const maxBody = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxBody+1))
	if err != nil || len(raw) > maxBody {
		out.Outcome = "incomplete_response"
		return out
	}
	var parsed struct {
		Choices []struct {
			Finish string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			Input json.RawMessage `json:"prompt_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(raw, &parsed) != nil || len(parsed.Choices) != 1 || (parsed.Choices[0].Finish != "stop" && parsed.Choices[0].Finish != "length") {
		out.Outcome = "incomplete_response"
		return out
	}
	var count int64
	if json.Unmarshal(parsed.Usage.Input, &count) != nil || count <= 0 {
		out.Outcome = "missing_or_invalid_usage"
		return out
	}
	out.Usage = &count
	out.Outcome = "verified"
	return out
}
func freeze(calibration []measurement) (int64, error) {
	if len(calibration) == 0 {
		return 0, errors.New("calibration missing")
	}
	factor := int64(10000)
	for _, m := range calibration {
		if m.Usage == nil || *m.Usage <= 0 || m.BaseInput <= 0 {
			return 0, errors.New("calibration contains unverified input")
		}
		// Integer ceiling; even anomalous provider usage cannot overflow.
		ratio := new(big.Int).Mul(big.NewInt(*m.Usage), big.NewInt(10000))
		ratio.Add(ratio, big.NewInt(m.BaseInput-1))
		ratio.Div(ratio, big.NewInt(m.BaseInput))
		if !ratio.IsInt64() || ratio.Int64() > 40000 {
			return 0, errors.New("required factor exceeds supported range")
		}
		if ratio.Int64() > factor {
			factor = ratio.Int64()
		}
	}
	return factor, nil
}
func screening(input, reserve, factor, limit int64) routing.CapacityCheck {
	target := routing.Target{Provider: routing.Provider{ID: "p"}, Model: routing.Model{ID: "m", ProviderID: "p", Enabled: true, Capabilities: routing.Capabilities{ContextLimit: limit}}}
	target.Model.ContextCalibration = &routing.ContextCalibration{FactorBPS: factor, Binding: target.CalibrationBinding(routing.ContextEstimatorVersion)}
	p, err := (&routing.Planner{}).PlanPreparedWithEstimate(context.Background(), routing.Snapshot{Providers: []routing.Provider{target.Provider}, Models: []routing.Model{target.Model}}, request("auto", "fixture"), func(routing.Target) error { return nil }, func(routing.Target) (routing.ContextEstimate, bool, error) {
		return routing.ContextEstimate{Method: routing.ContextEstimatorVersion, InputTokens: input, OutputReserve: reserve, TotalTokens: input + reserve, CoverageKnown: true}, false, nil
	})
	if err != nil {
		panic(err)
	}
	return p.CapacityChecks[0]
}
func evaluate(holdout []measurement, factor, limit int64) report {
	r := report{Factor: factor}
	for _, m := range holdout {
		if m.Usage == nil {
			r.Failed++
			continue
		}
		r.Inputs++
		check := screening(m.BaseInput, m.Reserve, factor, limit)
		if check.AdjustedInputTokens < *m.Usage {
			r.Underestimated++
		}
		fits := *m.Usage <= limit && m.Reserve <= limit-*m.Usage
		admitted := check.TotalTokens <= limit
		if !admitted {
			r.FallbackEligible++
		}
		if fits {
			r.VerifiedFit++
			if *m.Usage+m.Reserve >= limit*9/10 {
				r.NearLimitFit++
			}
			if !admitted {
				r.FalseExcluded++
			}
		} else {
			r.VerifiedOverflow++
			if admitted {
				r.FalseAdmitted++
			}
		}
	}
	r.Accepted = r.Inputs > 0 && r.NearLimitFit >= 30 && r.VerifiedOverflow >= 30 && r.Underestimated*100 <= r.Inputs*5 && r.FalseAdmitted == 0 && r.FalseExcluded*100 <= r.VerifiedFit*10
	return r
}

var classes = []string{"english", "chinese", "code", "mixed"}

func synthetic(class string, seed uint64, size int) string {
	rng := rand.New(rand.NewPCG(seed, seed^0xa214738))
	words := []string{"ledger", "shipment", "window", "revision", "worker", "region", "request", "sample", "balance", "channel", "record", "project"}
	var b strings.Builder
	b.WriteString("Read the synthetic reference below and reply only OK.\n")
	for b.Len() < size {
		a, c := words[rng.IntN(len(words))], words[rng.IntN(len(words))]
		n := rng.IntN(1000000)
		en := fmt.Sprintf("Record %d: the %s service checks each %s before the next scheduled update. Preserve the original order and report discrepancies.\n", n, a, c)
		zh := fmt.Sprintf("记录%d：系统在更新之前核对当前批次的数量、状态和归属。请保留处理顺序，遇到重复项目时检查历史版本，确保结果可以追溯。\n", n)
		code := fmt.Sprintf("func handle_%d(ctx context.Context, item %s) error { if item.%s == nil { return fmt.Errorf(\"missing item\") }; return store.Save(ctx, item) }\n", n, a, c)
		switch class {
		case "english":
			b.WriteString(en)
		case "chinese":
			b.WriteString(zh)
		case "code":
			b.WriteString(code)
		default:
			b.WriteString(en)
			b.WriteString(zh)
			b.WriteString(code)
		}
	}
	b.WriteString("\nEnd of reference. Reply only OK.")
	return b.String()
}
func save(path string, v any) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewEncoder(f).Encode(v)
}
func collect(client *http.Client, base, token, model, out string, samples []sample) ([]measurement, error) {
	// Validate the entire materialized partition before any calls from it.
	if model == "auto" || model == "" {
		return nil, errors.New("an explicit model is required")
	}
	for _, s := range samples {
		if err := routing.ValidateRequest(request(model, s.Text)); err != nil {
			return nil, errors.New("generated corpus violates request schema")
		}
	}
	f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := make([]measurement, 0, len(samples))
	for start := 0; start < len(samples); start += 4 {
		batch := samples[start:min(start+4, len(samples))]
		completed := make(chan measurement, len(batch))
		for _, s := range batch {
			go func(s sample) { completed <- measure(ctx, client, base, token, model, s) }(s)
		}
		unauthorized := false
		for range batch {
			m := <-completed
			if err = json.NewEncoder(f).Encode(m); err != nil {
				return results, err
			}
			if err = f.Sync(); err != nil {
				return results, err
			}
			results = append(results, m)
			fmt.Printf("%s: %s (HTTP %d)\n", m.ID, m.Outcome, m.Status)
			unauthorized = unauthorized || m.Status == 401 || m.Status == 403
		}
		if unauthorized {
			return results, errors.New("authorization failed; measurements stopped")
		}
	}
	return results, nil
}

func run() error {
	base := flag.String("url", "", "Router root URL")
	model := flag.String("model", "", "Explicit public model ID")
	bindingPath := flag.String("binding", "", "Sanitized current CalibrationBinding JSON file")
	out := flag.String("out", "", "New private evidence directory")
	limit := flag.Int64("context-limit", 256000, "Verified configured context window")
	paid := flag.Bool("allow-paid", false, "Confirm authorization for paid synthetic generation")
	flag.Parse()
	token := os.Getenv("JEV_ROUTER_INFERENCE_TOKEN")
	if !*paid || *base == "" || (*model == "" || *model == "auto") || *out == "" || token == "" || *limit < 100000 {
		return errors.New("URL, model, binding, output, inference credential and --allow-paid are required")
	}
	if !strings.HasPrefix(*base, "https://") {
		return errors.New("measurement requires HTTPS")
	}
	raw, err := os.ReadFile(*bindingPath)
	if err != nil {
		return errors.New("binding file unavailable")
	}
	var binding routing.CalibrationBinding
	if json.Unmarshal(raw, &binding) != nil || binding.EstimatorVersion != routing.ContextEstimatorVersion || binding.Coverage != "text_only" || binding.Endpoint == "" || binding.ProviderID == "" || binding.UpstreamName == "" {
		return errors.New("invalid Chat text calibration binding")
	}
	if err = os.Mkdir(*out, 0700); err != nil {
		return err
	}
	// The corpus partitions, grammar, seeds, sizing rule and reserves are fixed
	// before any measurements. Sizing uses only calibration usage, never holdout.
	manifest := map[string]any{"version": "synthetic_text_v2", "binding": binding, "model_id": *model, "context_limit": *limit, "classes": classes, "calibration_count": 16, "calibration_seeds": "2000..2015", "calibration_bytes": []int{64000, 128000, 256000, 512000}, "holdout_count": 64, "holdout_seeds": "20000..20063", "holdout_sizing": "target input 230000 + (index % 8)*1000; bytes from per-class calibration aggregate bytes/input ratio; scaled by context_limit/256000", "fit_reserve": 8192, "overflow_reserve": 40000, "assignment": "alternate groups of four; each group covers all four classes", "factor_rule": "max(10000, ceil(10000 * verified input / base input)) across calibration only", "live_output_cap": 32, "timeout_seconds": 300, "retries": 0, "max_concurrent_calls": 4, "text_block_max_bytes": 262144}
	if err = save(filepath.Join(*out, "manifest.json"), manifest); err != nil {
		return err
	}
	client := &http.Client{Timeout: 300 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") }}
	calibration := []sample{}
	sizes := []int{64000, 128000, 256000, 512000}
	for n := 0; n < 16; n++ {
		class := classes[n%4]
		seed := uint64(2000 + n)
		calibration = append(calibration, sample{ID: fmt.Sprintf("cal-%02d", n), Class: class, Seed: seed, Text: synthetic(class, seed, sizes[n/4])})
	}
	measured, err := collect(client, *base, token, *model, filepath.Join(*out, "calibration.jsonl"), calibration)
	if err != nil {
		return err
	}
	factor, err := freeze(measured)
	if err != nil {
		return err
	}
	if err = save(filepath.Join(*out, "frozen.json"), map[string]any{"factor_bps": factor, "binding": binding, "frozen_at": time.Now().UTC(), "calibration_samples": len(measured)}); err != nil {
		return err
	}
	fmt.Printf("Frozen factor: %d bps; holdout collection begins.\n", factor)
	var holdout []sample
	for n := 0; n < 64; n++ {
		class := classes[n%4]
		var totalBytes, totalUsage int64
		for _, m := range measured {
			if m.Class == class {
				totalBytes += int64(m.TextBytes)
				totalUsage += *m.Usage
			}
		}
		target := (230000 + int64(n%8)*1000) * *limit / 256000
		size := int(target * totalBytes / totalUsage)
		reserve := int64(8192)
		if n/4%2 == 1 {
			reserve = 40000
		}
		seed := uint64(20000 + n)
		holdout = append(holdout, sample{ID: fmt.Sprintf("hold-%02d", n), Class: class, Seed: seed, Text: synthetic(class, seed, size), Reserve: reserve})
	}
	results, err := collect(client, *base, token, *model, filepath.Join(*out, "holdout.jsonl"), holdout)
	if err != nil {
		return err
	}
	report := evaluate(results, factor, *limit)
	if err = save(filepath.Join(*out, "report.json"), report); err != nil {
		return err
	}
	encoded, _ := json.Marshal(report)
	fmt.Println(string(encoded))
	return nil
}
func main() {
	if len(os.Args) > 1 && (os.Args[1] == "freeze" || os.Args[1] == "accept" || os.Args[1] == "reproduce") {
		if err := acceptCommand(os.Args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "batch" {
		if err := batchCommand(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "replay" {
		if err := runReplay(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
