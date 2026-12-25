package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"
)

type batchOptions struct {
	Workers                                          int
	Subscription                                     bool
	URL, Model, Protocol, Out, Binding               string
	Limit, MaxOutput, InputRate, OutputRate, Ceiling int64
	Batch                                            int
	Paid                                             bool
	Freeze                                           string
}
type batchResult struct {
	Status                           int
	RequestID                        string `json:",omitempty"`
	ID                               int
	Estimated, Input, Output, Charge int64
	Verified                         bool
}

func batchCommand(args []string) error {
	var c batchOptions
	f := flag.NewFlagSet("batch", flag.ContinueOnError)
	f.StringVar(&c.URL, "url", "", "isolated Router origin")
	f.StringVar(&c.Binding, "binding", "", "verified binding revision digest")
	f.StringVar(&c.Model, "model", "", "explicit model")
	f.StringVar(&c.Protocol, "protocol", "chat", "chat or messages")
	f.StringVar(&c.Out, "out", "", "private run directory")
	f.StringVar(&c.Freeze, "freeze", "", "frozen policy digest for blind acceptance")
	f.Int64Var(&c.Limit, "context-limit", 0, "verified token limit")
	f.Int64Var(&c.MaxOutput, "max-output", 0, "maximum valid reserve")
	f.Int64Var(&c.InputRate, "input-rate", 0, "upper microcurrency units per million tokens")
	f.Int64Var(&c.OutputRate, "output-rate", 0, "upper microcurrency units per million tokens")
	f.Int64Var(&c.Ceiling, "ceiling", 0, "per-model cumulative microcurrency ceiling")
	f.IntVar(&c.Workers, "workers", 1, "concurrent subscription requests per wave (1 to 4)")
	f.IntVar(&c.Batch, "batch", 1, "1..5")
	f.BoolVar(&c.Subscription, "subscription", false, "authorized subscription with no metered overage")
	f.BoolVar(&c.Paid, "allow-paid", false, "permit paid requests")
	if err := f.Parse(args); err != nil {
		return err
	}
	return runBatch(c)
}
func (c batchOptions) validate() error {
	u, err := url.Parse(c.URL)
	if err != nil || u.User != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" || u.Path != "" ||
		u.Scheme != "https" && (u.Scheme != "http" || !slices.Contains([]string{"127.0.0.1", "localhost", "::1"}, u.Hostname())) {
		return errors.New("use isolated HTTPS origin or loopback")
	}
	if c.Workers < 0 || c.Workers > 4 || c.Workers > 1 && !c.Subscription {
		return errors.New("only subscriptions allow bounded waves")
	}
	if c.Batch < 1 || c.Batch > 5 || c.Batch == 5 && c.Freeze == "" || c.Model == "" || c.Model == "auto" || c.Out == "" || c.Binding == "" || c.Limit < 8192 || c.Limit > 10000000 || c.MaxOutput < 32 || c.MaxOutput > c.Limit || c.Protocol != "chat" && c.Protocol != "messages" {
		return errors.New("invalid batch, binding, protocol, limits, freeze or model")
	}
	if c.Subscription {
		if c.InputRate != 0 || c.OutputRate != 0 || c.Ceiling != 0 || c.Paid && os.Getenv("JEV_ROUTER_INFERENCE_TOKEN") == "" {
			return errors.New("subscription runs require a token and no metered billing settings")
		}
		return nil
	}
	if c.Paid && (c.Ceiling <= 0 || c.InputRate <= 0 || c.OutputRate <= 0 || max(c.InputRate, c.OutputRate) > 10000000000 || os.Getenv("JEV_ROUTER_INFERENCE_TOKEN") == "") {
		return errors.New("paid collection requires capped prices, budget and inference token")
	}
	return nil
}
func (c batchOptions) cost(in, out int64) int64 {
	return (in*c.InputRate + out*c.OutputRate + 999999) / 1000000
}

func countUsage(raw []byte, protocol string) (int64, int64, bool) {
	var body struct {
		Choices []struct {
			Reason string `json:"finish_reason"`
		}
		Stop  string `json:"stop_reason"`
		Usage map[string]json.RawMessage
	}
	if json.Unmarshal(raw, &body) != nil {
		return 0, 0, false
	}
	get := func(key string, optional bool) int64 {
		v, ok := body.Usage[key]
		if !ok && optional {
			return 0
		}
		var n int64
		if string(v) == "null" || json.Unmarshal(v, &n) != nil || n < 0 {
			return -1
		}
		return n
	}
	if protocol == "chat" {
		if len(body.Choices) != 1 || (body.Choices[0].Reason != "stop" && body.Choices[0].Reason != "length") {
			return 0, 0, false
		}
		i, o := get("prompt_tokens", false), get("completion_tokens", false)
		return i, o, i > 0 && o >= 0
	}
	if body.Stop != "end_turn" && body.Stop != "max_tokens" {
		return 0, 0, false
	}
	i, o := get("input_tokens", false), get("output_tokens", false)
	if i < 0 || o < 0 {
		return 0, 0, false
	}
	for _, k := range []string{"cache_read_input_tokens", "cache_creation_input_tokens"} {
		v := get(k, true)
		if v < 0 || v > math.MaxInt64-i {
			return 0, 0, false
		}
		i += v
	}
	return i, o, i > 0
}
func (c batchOptions) call(client *http.Client, raw []byte, r batchResult) batchResult {
	path := "/v1/chat/completions"
	if c.Protocol == "messages" {
		path = "/v1/messages"
	}
	req, err := http.NewRequest("POST", c.URL+path, bytes.NewReader(raw))
	if err != nil {
		return r
	}
	req.Header.Set("Authorization", "Bearer "+os.Getenv("JEV_ROUTER_INFERENCE_TOKEN"))
	req.Header.Set("Content-Type", "application/json")
	if c.Protocol == "messages" {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	res, err := client.Do(req)
	if err != nil {
		return r
	}
	defer res.Body.Close()
	r.Status = res.StatusCode
	if res.StatusCode != 200 {
		r.RequestID = res.Header.Get("X-Request-ID")
		return r
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 1048577))
	if err != nil || len(b) > 1048576 {
		return r
	}
	i, o, ok := countUsage(b, c.Protocol)
	if ok && i <= c.Limit && o <= 32 {
		r.Input = i
		r.Output = o
		r.Charge = c.cost(i, o)
		r.Verified = true
	}
	return r
}

func runBatch(c batchOptions) error {
	if err := c.validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(c.Out, 0700); err != nil {
		return err
	}
	var fixtures []fixture
	for i := range 512 {
		fixtures = append(fixtures, fixtureFor(i, c.Limit))
	}
	manifest := struct {
		Target, Model, Binding, Protocol        string
		Subscription                            bool
		Limit, MaxOutput, InputRate, OutputRate int64
		Cases                                   []fixture
	}{fmt.Sprintf("%x", sha256.Sum256([]byte(c.URL))), c.Model, c.Binding, c.Protocol, c.Subscription, c.Limit, c.MaxOutput, c.InputRate, c.OutputRate, fixtures}
	if err := pinFile(filepath.Join(c.Out, "manifest.json"), manifest); err != nil {
		return err
	}
	if c.Batch >= 4 {
		if err := c.freezeBoundary(fixtures); err != nil {
			return err
		}
	}
	if c.Batch == 5 {
		if err := pinExisting(filepath.Join(c.Out, "freeze.json"), c.Freeze); err != nil {
			return err
		}
	}
	start, end := ends[c.Batch-1], ends[c.Batch]
	for _, f := range fixtures[start:end] {
		if _, _, err := f.body(c.Protocol, c.Model); err != nil {
			return fmt.Errorf("fixture %d: %w", f.ID, err)
		}
	}
	if !c.Paid {
		return nil
	}
	client := &http.Client{Timeout: 5 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	spent := int64(0)
	var pending []fixture
	for _, f := range fixtures[:end] {
		file := filepath.Join(c.Out, fmt.Sprintf("%03d", f.ID))
		prior, err := os.ReadFile(file + ".json")
		if err == nil {
			var r batchResult
			if json.Unmarshal(prior, &r) != nil || !r.Verified || r.ID != f.ID || r.Input <= 0 || r.Input > c.Limit || r.Output < 0 || r.Output > 32 || r.Charge != c.cost(r.Input, r.Output) {
				return errors.New("quarantined or invalid measurement")
			}
			spent += r.Charge
			continue
		}
		if !os.IsNotExist(err) || f.ID < start {
			return errors.New("incomplete preceding batch")
		}
		if _, e := os.Stat(file + ".pending"); !os.IsNotExist(e) {
			return errors.New("unresolved pending request")
		}
		pending = append(pending, f)
	}
	workers := max(c.Workers, 1)
	for start := 0; start < len(pending); start += workers {
		wave := pending[start:min(start+workers, len(pending))]
		maxCharge := c.cost(c.Limit, 32)
		if c.Ceiling-spent < maxCharge {
			return errors.New("insufficient remaining budget")
		}
		type outcome struct {
			result batchResult
			err    error
		}
		results := make(chan outcome, len(wave))
		for _, f := range wave {
			go func() {
				r, err := c.measure(client, f)
				results <- outcome{r, err}
			}()
		}
		var failure error
		for range wave {
			res := <-results
			if res.err != nil {
				failure = res.err
				continue
			}
			spent += res.result.Charge
			fmt.Printf("verified=%d estimated=%d input=%d output=%d\n", res.result.ID, res.result.Estimated, res.result.Input, res.result.Output)
		}
		if failure != nil {
			return failure
		}
	}
	if c.Subscription {
		fmt.Printf("completed=%d subscription\n", end)
		return nil
	}
	fmt.Printf("completed=%d cumulative_charge_upper_bound=%d\n", end, spent)
	return nil
}
func (c batchOptions) measure(client *http.Client, f fixture) (batchResult, error) {
	file := filepath.Join(c.Out, fmt.Sprintf("%03d", f.ID))
	maxCharge := c.cost(c.Limit, 32)
	raw, e, err := f.body(c.Protocol, c.Model)
	if err != nil {
		return batchResult{}, err
	}
	r := batchResult{ID: f.ID, Estimated: e.InputTokens, Charge: maxCharge}
	if err := save(file+".pending", r); err != nil {
		return r, errors.New("checkpoint unavailable or uncertain prior charge; do not replay")
	}
	r = c.call(client, raw, r)
	if err := save(file+".json", r); err != nil {
		return r, err
	}
	if !r.Verified {
		return r, fmt.Errorf("unverified measurement %d; reconcile before continuing", r.ID)
	}
	return r, nil
}

func pinFile(path string, value any) error {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return save(path, value)
	}
	if err != nil {
		return err
	}
	expected, err := json.Marshal(value)
	if err != nil || !bytes.Equal(bytes.TrimSpace(b), expected) {
		return errors.New("frozen manifest changed")
	}
	return nil
}

func (c batchOptions) freezeBoundary(fixtures []fixture) error {
	ratios := map[string][]float64{}
	for _, f := range fixtures[64:128] {
		raw, err := os.ReadFile(filepath.Join(c.Out, fmt.Sprintf("%03d.json", f.ID)))
		var result batchResult
		if err != nil || json.Unmarshal(raw, &result) != nil || !result.Verified || result.ID != f.ID || result.Input <= 0 || result.Input > c.Limit {
			return errors.New("missing verified development measurements")
		}
		ratios[f.Class] = append(ratios[f.Class], float64(result.Input)/float64(f.Bytes))
	}
	for i := 256; i < len(fixtures); i++ {
		f := &fixtures[i]
		if !f.Priority {
			continue
		}
		sizes := ratios[f.Class]
		if len(sizes) == 0 {
			return errors.New("missing input class")
		}
		slices.Sort(sizes)
		median := (sizes[(len(sizes)-1)/2] + sizes[len(sizes)/2]) / 2
		n := float64(c.Limit-c.MaxOutput/2) / median
		if n < 1024 || n > 15<<20 {
			return errors.New("boundary fixture outside safe request size")
		}
		f.Bytes = int(n)
	}
	return pinFile(filepath.Join(c.Out, "boundary.json"), fixtures[256:])
}
