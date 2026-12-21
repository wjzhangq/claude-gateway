// Package usage parses token usage from upstream responses. It is shared by
// the backend, public and AWS proxy channels so all channels count tokens
// (and money) the same way.
package usage

import (
	"encoding/json"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// ParseTokens extracts token counts from a response body or a single SSE
// data payload. Handles:
//   - OpenAI:    usage.prompt_tokens / completion_tokens
//   - Anthropic: usage.input_tokens / output_tokens, including the nested
//     message.usage of message_start events, plus
//     cache_creation_input_tokens / cache_read_input_tokens.
//   - OpenAI Responses: top-level usage of a non-streaming body and the
//     response.usage of a response.completed SSE event. Responses input_tokens
//     includes cached tokens, so input_tokens_details.cached_tokens is moved
//     from input into cacheRead to match the Anthropic accounting the rest of
//     the gateway prices against.
//
// Fields absent from the payload come back as 0. Within an SSE stream 0
// means "not reported in this event", not "zero tokens" — callers must merge
// events field-by-field (see Accumulator) rather than overwrite wholesale:
// Anthropic's message_delta reports only output_tokens and would clobber the
// input_tokens seen in message_start.
func ParseTokens(data []byte) (input, output, cacheRead, cacheWrite int) {
	type usageDetails struct {
		CachedTokens int `json:"cached_tokens"`
	}
	var r struct {
		Usage struct {
			// OpenAI format
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			// Anthropic format
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			// OpenAI Responses format
			InputTokensDetails usageDetails `json:"input_tokens_details"`
		} `json:"usage"`
		// message_start nests usage under "message"
		Message struct {
			Usage struct {
				InputTokens              int `json:"input_tokens"`
				OutputTokens             int `json:"output_tokens"`
				CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
				CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
		// response.completed rotates usage under "response"
		Response struct {
			Usage struct {
				InputTokens        int          `json:"input_tokens"`
				OutputTokens       int          `json:"output_tokens"`
				InputTokensDetails usageDetails `json:"input_tokens_details"`
			} `json:"usage"`
		} `json:"response"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return
	}
	cached := r.Usage.InputTokensDetails.CachedTokens + r.Response.Usage.InputTokensDetails.CachedTokens
	input = r.Usage.PromptTokens + r.Usage.InputTokens + r.Message.Usage.InputTokens + r.Response.Usage.InputTokens - cached
	if input < 0 {
		input = 0
	}
	output = r.Usage.CompletionTokens + r.Usage.OutputTokens + r.Message.Usage.OutputTokens + r.Response.Usage.OutputTokens
	cacheRead = r.Usage.CacheReadInputTokens + r.Message.Usage.CacheReadInputTokens + cached
	cacheWrite = r.Usage.CacheCreationInputTokens + r.Message.Usage.CacheCreationInputTokens
	return
}

// Accumulator merges per-event token reports across an SSE stream
// field-by-field: a non-zero field updates the stored value, a zero field
// leaves it untouched. SawUsage records whether ANY usage data was seen;
// callers should only fall back to heuristic estimation when it is false
// (a legitimate cache-hit response can report input_tokens=0).
type Accumulator struct {
	Input      int
	Output     int
	CacheRead  int
	CacheWrite int
	SawUsage   bool
}

// Add merges one parsed payload (from ParseTokens) into the accumulator.
func (a *Accumulator) Add(input, output, cacheRead, cacheWrite int) {
	if input > 0 || output > 0 || cacheRead > 0 || cacheWrite > 0 {
		a.SawUsage = true
	}
	if input > 0 {
		a.Input = input
	}
	if output > 0 {
		a.Output = output
	}
	if cacheRead > 0 {
		a.CacheRead = cacheRead
	}
	if cacheWrite > 0 {
		a.CacheWrite = cacheWrite
	}
}

// InjectStreamOptions adds stream_options.include_usage to an OpenAI-protocol
// streaming request body so the upstream reports real token counts in a final
// usage chunk. Without it many OpenAI-compatible upstreams stream no usage at
// all, forcing the caller onto heuristic estimation that overstates cost.
//
// The body is returned unchanged when it is not valid JSON, when stream is not
// true (non-streaming responses always carry usage), or when the client already
// set stream_options — a client's own choice is never overwritten.
// It reads and writes through gjson/sjson rather than unmarshalling the body
// into a map: the two guard checks allocate nothing, the write touches only the
// spliced region, and every other byte — key order, number formatting, large
// integer IDs that a float64 round-trip would silently round — is preserved.
func InjectStreamOptions(body []byte) []byte {
	// gjson reads fields out of malformed input rather than failing: it will
	// report stream=true for a truncated `{"stream":true`, and sjson would then
	// splice into the broken body and emit garbage. Validate first so an
	// invalid body is handed back untouched, as the previous
	// json.Unmarshal-based implementation did.
	if !gjson.ValidBytes(body) {
		return body
	}

	if !gjson.GetBytes(body, "stream").Bool() {
		return body
	}

	if gjson.GetBytes(body, "stream_options").Exists() {
		return body
	}

	newBody, err := sjson.SetBytes(body, "stream_options.include_usage", true)
	if err != nil {
		return body
	}
	return newBody
}
