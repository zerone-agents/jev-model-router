package provider

import (
	"context"
	"encoding/json"
	"github.com/zerone-agents/jev-model-router/internal/failurecapture"
	"io"
	"sync"
	"sync/atomic"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/zerone-agents/jev-model-router/internal/routing"
)

type capturedErrorKey struct{}
type capturedError struct {
	sync.Mutex
	err *routing.UpstreamError
}

// The SDK discards RawResponse for OpenAI SSE errors. Observe signatures before
// projecting errors at its reader boundary: this reader can run ahead of Next.
// Keep original frames, normal parsing and terminal behavior unchanged.
func captureStreamErrors(ctx *schemas.BifrostContext, taps ...func(int, string, []byte, string)) *atomic.Int64 {
	verified := new(atomic.Int64)
	state := &capturedError{}
	signatures, _ := ctx.Value(signatureRedactionKey{}).(*signatureRedaction)
	if signatures == nil {
		signatures = &signatureRedaction{}
		ctx.SetValue(signatureRedactionKey{}, signatures)
	}
	ctx.SetValue(capturedErrorKey{}, state)
	ctx.SetValue(schemas.BifrostContextKeySSEReaderFactory, &providerUtils.SSEReaderFactory{
		NewDataReader: func(reader io.Reader) providerUtils.SSEDataReader {
			if len(taps) != 0 {
				reader = failurecapture.ObserveNativeStream(reader, taps[0])
			}
			return &errorDataReader{verified: verified, SSEDataReader: providerUtils.GetSSEDataReader(nil, reader), state: state, ctx: ctx, signatures: signatures}
		},
	})
	return verified
}

type errorDataReader struct {
	providerUtils.SSEDataReader
	evidence   chatEvidence
	verified   *atomic.Int64
	state      *capturedError
	ctx        context.Context
	signatures *signatureRedaction
}

func (r *errorDataReader) ReadDataLine() ([]byte, error) {
	b, err := r.SSEDataReader.ReadDataLine()
	if err == io.EOF && r.SawDoneMarker() && r.evidence.finished && !r.evidence.invalid && r.verified != nil {
		r.verified.Store(r.evidence.input)
	}
	if err == nil {
		r.evidence.observe(b)
		var v signatureErrorEnvelope
		if json.Unmarshal(b, &v) == nil {
			r.signatures.observe(v)
			// Match the SDK's error branch. Malformed events remain parse errors.
			if message, ok := v.Error["message"].(string); ok && message != "" {
				details := sanitizeProviderUpstream(r.ctx, b)
				reported := ""
				if details != nil {
					if envelope, ok := details.Body.(map[string]any); ok {
						if upstream, ok := envelope["error"].(map[string]any); ok {
							reported = routing.ReportedErrorCode(upstream)
						}
					}
				}
				r.state.Lock()
				r.state.err = &routing.UpstreamError{Status: 502, ReportedCode: reported, Details: details, Body: map[string]any{"message": "upstream stream failed", "type": "upstream_error", "code": "upstream_error", "param": nil}}
				r.state.Unlock()
			}
		}
	}
	return b, err
}
func (r *errorDataReader) SawDoneMarker() bool {
	return providerUtils.SSEStreamEndedOnMarker(r.SSEDataReader)
}
func (r *errorDataReader) EndOnCommentAfterFinish() {
	providerUtils.SSEEndOnCommentAfterFinish(r.SSEDataReader)
}
func (r *errorDataReader) EndedOnComment() bool {
	return providerUtils.SSEEndedOnComment(r.SSEDataReader)
}
