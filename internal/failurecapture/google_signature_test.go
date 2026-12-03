package failurecapture

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestGoogleSignaturesOmittedFromSafeCapture(t *testing.T) {
	message := `{"role":"assistant","content":"answer","extra_content":{"google":{"thought_signature":"PRIVATE_MESSAGE_SIGNATURE"}},"tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":"read","arguments":"{}"},"extra_content":{"google":{"thought_signature":"PRIVATE_TOOL_SIGNATURE"}}}]}`
	for name, raw := range map[string]string{
		"request":  `{"messages":[` + message + `]}`,
		"response": `{"choices":[{"index":0,"message":` + message + `,"finish_reason":"tool_calls"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			projection := ProjectJSON([]byte(raw))
			encoded, err := json.Marshal(projection)
			if err != nil || !projection.Omitted || projection.Invalid || bytes.Contains(encoded, []byte("PRIVATE_")) {
				t.Fatalf("unsafe signature capture: %s (%v)", encoded, err)
			}
		})
	}
	stream := NewStream(4096)
	stream.Feed([]byte("data: {\"choices\":[{\"index\":0,\"delta\":" + message + "}]}\n\ndata: [DONE]\n\n"))
	stream.Finish("eof")
	encoded, err := json.Marshal(stream)
	if err != nil || bytes.Contains(encoded, []byte("PRIVATE_")) || len(stream.Frames) != 2 || !stream.Frames[0].Omitted || stream.Terminal != "done" {
		t.Fatalf("unsafe signature stream capture: %s (%v)", encoded, err)
	}
}

func TestGoogleSignatureOriginalRequestsRemainReplayable(t *testing.T) {
	raw := []byte(`{ "messages": [{"role":"assistant","extra_content":{"google":{"thought_signature":"PRIVATE_SIGNATURE\\opaque\n"}}}] }`)
	original := ObserveOriginal(io.NopCloser(bytes.NewReader(raw)), int64(len(raw)))
	if _, err := io.Copy(io.Discard, original); err != nil {
		t.Fatal(err)
	}
	if body := original.Result(); body.State != "complete" || !bytes.Equal(body.Bytes, raw) {
		t.Fatal("client original lost exact signature bytes")
	}
	collector := &Collector{}
	record := BeginNative(WithCollector(context.Background(), collector), nil)
	record(0, "request", raw, "complete")
	originals, omitted := collector.OriginalRequests()
	if omitted || len(originals) != 1 || originals[0].Body.State != "complete" || !bytes.Equal(originals[0].Body.Bytes, raw) {
		t.Fatal("outbound original lost exact signature bytes")
	}
	if strings.Contains(string(collector.Evidence()), "PRIVATE_SIGNATURE") {
		t.Fatal("original signature leaked into safe evidence")
	}
}
