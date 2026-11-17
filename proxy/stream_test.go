package proxy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIsStreamingRequest(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		expected bool
	}{
		{
			name:     "streaming request with stream true",
			body:     `{"model": "gpt-4", "messages": [], "stream": true}`,
			expected: true,
		},
		{
			name:     "streaming request with stream true and spaces",
			body:     `{"model": "gpt-4", "messages": [], "stream": true }`,
			expected: true,
		},
		{
			name:     "non-streaming request with stream false",
			body:     `{"model": "gpt-4", "messages": [], "stream": false}`,
			expected: false,
		},
		{
			name:     "non-streaming request without stream parameter",
			body:     `{"model": "gpt-4", "messages": []}`,
			expected: false,
		},
		{
			name:     "empty body",
			body:     "",
			expected: false,
		},
		{
			name:     "malformed JSON",
			body:     `{"model": "gpt-4", "messages": [], "stream":`,
			expected: false,
		},
		{
			name:     "stream true in message content should not match",
			body:     `{"model": "gpt-4", "messages": [{"role": "user", "content": "set \"stream\": true in the body"}], "stream": false}`,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isStreamingRequest([]byte(tt.body))
			if result != tt.expected {
				t.Errorf("isStreamingRequest() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestIsStreamingRequest_NoBody(t *testing.T) {
	result := isStreamingRequest(nil)
	if result {
		t.Error("isStreamingRequest() should return false for nil body")
	}
}

func TestIsResponsesTerminationEvent(t *testing.T) {
	tests := []struct {
		name string
		line string
		want bool
	}{
		{name: "completed exact", line: "event: response.completed", want: true},
		{name: "completed with whitespace", line: "  event: response.completed\r\n", want: true},
		{name: "error exact", line: "event: error", want: true},
		{name: "non termination", line: "event: response.output_text.delta", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isResponsesTerminationEvent(tt.line); got != tt.want {
				t.Fatalf("isResponsesTerminationEvent(%q) = %v, want %v", tt.line, got, tt.want)
			}
		})
	}
}

// streamResponseHelper calls streamResponse on a zero-value Handler to keep tests simple.
func streamResponseHelper(t *testing.T, ssePayload string, endpoint string) string {
	t.Helper()
	h := &Handler{}
	rec := httptest.NewRecorder()
	body := io.NopCloser(strings.NewReader(ssePayload))
	if err := h.streamResponse(rec, body, endpoint); err != nil {
		t.Fatalf("streamResponse returned error: %v", err)
	}
	return rec.Body.String()
}

func TestStreamResponse_ChatCompletions_DataDone(t *testing.T) {
	sse := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n"
	got := streamResponseHelper(t, sse, "/chat/completions")
	if !strings.Contains(got, "data: [DONE]") {
		t.Fatal("expected data: [DONE] in output")
	}
}

func TestStreamResponse_Responses_CompletedEvent(t *testing.T) {
	sse := strings.Join([]string{
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"hi"}`,
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{}}`,
		"",
	}, "\n")
	got := streamResponseHelper(t, sse, "/responses")
	if !strings.Contains(got, "event: response.completed") {
		t.Fatal("expected event: response.completed in output")
	}
	if !strings.Contains(got, `"type":"response.completed"`) {
		t.Fatal("expected response.completed data line in output")
	}
}

// Regression test: data: [DONE] before response.completed must NOT terminate a
// /responses stream early — the proxy must still forward response.completed.
func TestStreamResponse_Responses_DataDoneBeforeCompleted(t *testing.T) {
	sse := strings.Join([]string{
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"hi"}`,
		"",
		"data: [DONE]",
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{}}`,
		"",
	}, "\n")
	got := streamResponseHelper(t, sse, "/responses")
	if !strings.Contains(got, "event: response.completed") {
		t.Fatalf("response.completed must be forwarded even when data: [DONE] appears first.\nGot:\n%s", got)
	}
}

func TestStreamResponse_Responses_ErrorTermination(t *testing.T) {
	sse := strings.Join([]string{
		"event: error",
		`data: {"type":"error","message":"something broke"}`,
		"",
	}, "\n")
	got := streamResponseHelper(t, sse, "/responses")
	if !strings.Contains(got, "event: error") {
		t.Fatal("expected event: error in output")
	}
}

func TestStreamResponse_Responses_IncompleteTermination(t *testing.T) {
	sse := strings.Join([]string{
		"event: response.incomplete",
		`data: {"type":"response.incomplete"}`,
		"",
	}, "\n")
	got := streamResponseHelper(t, sse, "/responses")
	if !strings.Contains(got, "event: response.incomplete") {
		t.Fatal("expected event: response.incomplete in output")
	}
}

func TestHeadersSentError(t *testing.T) {
	inner := errors.New("read: connection reset")
	hse := &headersSentError{err: inner}

	if hse.Error() != inner.Error() {
		t.Fatalf("Error() = %q, want %q", hse.Error(), inner.Error())
	}
	if !errors.Is(hse, inner) {
		t.Fatal("Unwrap should expose the inner error")
	}

	// errors.As should match *headersSentError
	var target *headersSentError
	if !errors.As(hse, &target) {
		t.Fatal("errors.As should match *headersSentError")
	}
}

// --- Issue 5: Stream EOF without terminal event ---

func TestStreamResponsesAsChatChunks_NoTerminalEvent(t *testing.T) {
	// Simulate a stream that ends without a terminal event
	sseData := "event: response.created\n" +
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-4"}}` + "\n\n" +
		"event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","delta":"hello"}` + "\n\n"

	rec := httptest.NewRecorder()
	body := io.NopCloser(strings.NewReader(sseData))

	err := streamResponsesAsChatChunks(rec, body)
	if err == nil {
		t.Fatal("expected error when stream ends without terminal event")
	}
	if !strings.Contains(err.Error(), "terminal event") {
		t.Errorf("error should mention terminal event, got: %s", err.Error())
	}
}

func TestStreamResponsesAsChatChunks_WithTerminalEvent(t *testing.T) {
	// Normal stream with terminal event should succeed
	sseData := "event: response.created\n" +
		`data: {"type":"response.created","response":{"id":"resp_1","model":"gpt-4"}}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-4","status":"completed"}}` + "\n\n"

	rec := httptest.NewRecorder()
	body := io.NopCloser(strings.NewReader(sseData))

	err := streamResponsesAsChatChunks(rec, body)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestStreamChatChunksAsResponsesEvents_NoTerminalEvent(t *testing.T) {
	// Chat stream that ends without [DONE] should error
	sseData := `data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-4","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}` + "\n\n" +
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"gpt-4","choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}` + "\n\n"

	rec := httptest.NewRecorder()
	body := io.NopCloser(strings.NewReader(sseData))

	err := streamChatChunksAsResponsesEvents(rec, body)
	if err == nil {
		t.Fatal("expected error when chat stream ends without [DONE]")
	}
	if !strings.Contains(err.Error(), "[DONE]") {
		t.Errorf("error should mention [DONE], got: %s", err.Error())
	}
}

func parseSSEDataEvents(t *testing.T, rawSSE string) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, line := range strings.Split(rawSSE, "\n") {
		payload, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		trimmed := strings.TrimSpace(payload)
		if trimmed == "" || trimmed == "[DONE]" {
			continue
		}
		var ev map[string]any
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&ev); err != nil {
			t.Fatalf("failed to decode SSE data line %q: %v", line, err)
		}
		events = append(events, ev)
	}
	return events
}

func TestStreamResponse_Responses_StabilizesRotatingMessageItemIDs(t *testing.T) {
	sse := strings.Join([]string{
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_1"}}`,
		"",
		"event: response.output_item.added",
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"copilot_added_b64","role":"assistant","phase":"commentary","status":"in_progress","content":[]}}`,
		"",
		"event: response.content_part.added",
		`data: {"type":"response.content_part.added","output_index":0,"content_index":0,"item_id":"copilot_part_b64","part":{"type":"output_text","text":""}}`,
		"",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"in5L2AUdsf_rotated_delta_b64","delta":"Hello <world> & friends"}`,
		"",
		"event: response.output_text.done",
		`data: {"type":"response.output_text.done","output_index":0,"content_index":0,"item_id":"copilot_text_done_b64","text":"Hello <world> & friends"}`,
		"",
		"event: response.content_part.done",
		`data: {"type":"response.content_part.done","output_index":0,"content_index":0,"item_id":"copilot_part_done_b64","part":{"type":"output_text","text":"Hello <world> & friends"}}`,
		"",
		"event: response.output_item.done",
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"copilot_done_b64","role":"assistant","phase":"commentary","status":"completed","content":[{"type":"output_text","text":"Hello <world> & friends"}]}}`,
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"gpt-6.1-sol","output":[{"type":"message","id":"copilot_snapshot_b64","role":"assistant","phase":"commentary","status":"completed","content":[{"type":"output_text","text":"Hello <world> & friends"}]}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		"",
	}, "\n")

	got := streamResponseHelper(t, sse, "/responses")
	if strings.Contains(got, `\u003c`) || strings.Contains(got, `\u0026`) {
		t.Fatalf("rewritten JSON should not HTML-escape characters: %s", got)
	}

	events := parseSSEDataEvents(t, got)
	if len(events) != 8 {
		t.Fatalf("expected 8 events, got %d", len(events))
	}

	addedItem := events[1]["item"].(map[string]any)
	if addedItem["id"] != "copilot_added_b64" {
		t.Errorf("added item.id = %v, want copilot_added_b64", addedItem["id"])
	}
	for _, idx := range []int{2, 3, 4, 5} {
		if events[idx]["item_id"] != "copilot_added_b64" {
			t.Errorf("events[%d].item_id = %v, want copilot_added_b64", idx, events[idx]["item_id"])
		}
	}
	doneItem := events[6]["item"].(map[string]any)
	if doneItem["id"] != "copilot_added_b64" {
		t.Errorf("done item.id = %v, want copilot_added_b64", doneItem["id"])
	}
	if doneItem["phase"] != "commentary" {
		t.Errorf("done item.phase = %v, want commentary", doneItem["phase"])
	}
	completedResp := events[7]["response"].(map[string]any)
	completedOutput := completedResp["output"].([]any)
	completedItem := completedOutput[0].(map[string]any)
	if completedItem["id"] != "copilot_added_b64" {
		t.Errorf("completed output[0].id = %v, want copilot_added_b64", completedItem["id"])
	}
}

func TestStreamResponse_Responses_InterleavedOutputIndicesPreserveSeparateIDsAndCallID(t *testing.T) {
	sse := strings.Join([]string{
		"event: response.output_item.added",
		`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_start","role":"assistant","content":[]}}`,
		"",
		"event: response.output_item.added",
		`data: {"type":"response.output_item.added","output_index":1,"item":{"type":"reasoning","id":"rs_start","summary":[]}}`,
		"",
		"event: response.output_item.added",
		`data: {"type":"response.output_item.added","output_index":2,"item":{"type":"function_call","id":"fc_start","call_id":"call_1","name":"read_file","arguments":""}}`,
		"",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","output_index":0,"item_id":"msg_delta","content_index":0,"delta":"Checking."}`,
		"",
		"event: response.reasoning_summary_text.delta",
		`data: {"type":"response.reasoning_summary_text.delta","output_index":1,"item_id":"rs_delta","summary_index":0,"delta":"Need a file."}`,
		"",
		"event: response.function_call_arguments.delta",
		`data: {"type":"response.function_call_arguments.delta","output_index":2,"item_id":"fc_delta","delta":"{}"}`,
		"",
		"event: response.output_item.done",
		`data: {"type":"response.output_item.done","output_index":2,"item":{"type":"function_call","id":"fc_done","call_id":"call_1","name":"read_file","arguments":"{}"}}`,
		"",
		"event: response.output_item.done",
		`data: {"type":"response.output_item.done","output_index":1,"item":{"type":"reasoning","id":"rs_done","summary":[{"type":"summary_text","text":"Need a file."}],"encrypted_content":"upstream-signed-reasoning"}}`,
		"",
		"event: response.output_item.done",
		`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_done","role":"assistant","content":[{"type":"output_text","text":"Checking."}]}}`,
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{"id":"resp_1","output":[{"type":"message","id":"msg_snap"},{"type":"reasoning","id":"rs_snap","encrypted_content":"upstream-signed-reasoning"},{"type":"function_call","id":"fc_snap","call_id":"call_1","arguments":"{}"}]}}`,
		"",
	}, "\n")

	got := streamResponseHelper(t, sse, "/responses")
	events := parseSSEDataEvents(t, got)
	if len(events) != 10 {
		t.Fatalf("expected 10 events, got %d", len(events))
	}

	if events[3]["item_id"] != "msg_start" {
		t.Errorf("events[3].item_id = %v, want msg_start", events[3]["item_id"])
	}
	if events[4]["item_id"] != "rs_start" {
		t.Errorf("events[4].item_id = %v, want rs_start", events[4]["item_id"])
	}
	if events[5]["item_id"] != "fc_start" {
		t.Errorf("events[5].item_id = %v, want fc_start", events[5]["item_id"])
	}

	fcDone := events[6]["item"].(map[string]any)
	if fcDone["id"] != "fc_start" || fcDone["call_id"] != "call_1" {
		t.Errorf("fcDone = %+v, want id=fc_start and call_id=call_1", fcDone)
	}
	rsDone := events[7]["item"].(map[string]any)
	if rsDone["id"] != "rs_start" || rsDone["encrypted_content"] != "upstream-signed-reasoning" {
		t.Errorf("rsDone = %+v, want id=rs_start and encrypted_content preserved", rsDone)
	}
	msgDone := events[8]["item"].(map[string]any)
	if msgDone["id"] != "msg_start" {
		t.Errorf("msgDone.id = %v, want msg_start", msgDone["id"])
	}

	out := events[9]["response"].(map[string]any)["output"].([]any)
	if out[0].(map[string]any)["id"] != "msg_start" {
		t.Errorf("output[0].id = %v, want msg_start", out[0].(map[string]any)["id"])
	}
	if out[1].(map[string]any)["id"] != "rs_start" {
		t.Errorf("output[1].id = %v, want rs_start", out[1].(map[string]any)["id"])
	}
	if out[2].(map[string]any)["id"] != "fc_start" || out[2].(map[string]any)["call_id"] != "call_1" {
		t.Errorf("output[2] = %+v, want id=fc_start and call_id=call_1", out[2])
	}
}

func TestStreamResponse_Responses_UnchangedIDsPreservedVerbatim(t *testing.T) {
	sse := strings.Join([]string{
		": keepalive",
		"",
		"id: upstream-event-1",
		"retry: 1000",
		"event: response.output_item.added",
		`data: { "type": "response.output_item.added", "output_index": 0, "item": { "type": "message", "id": "stable_id" } }`,
		"",
		"event: response.output_text.delta",
		`data: { "type": "response.output_text.delta", "output_index": 0, "item_id": "stable_id", "delta": "hi" }`,
		"",
		"event: response.completed",
		`data: { "type": "response.completed", "response": { "output": [ { "type": "message", "id": "stable_id" } ] } }`,
		"",
	}, "\n")

	got := streamResponseHelper(t, sse, "/responses")
	if got != sse {
		t.Fatalf("expected unchanged SSE to be preserved byte-for-byte.\nGot:\n%q\nWant:\n%q", got, sse)
	}
}

