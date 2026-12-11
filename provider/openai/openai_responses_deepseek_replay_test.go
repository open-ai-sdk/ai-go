package openai

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/open-ai-sdk/ai-go/aikit"
	"github.com/open-ai-sdk/ai-go/llm"
)

func TestDeepSeekResponsesToolContinuation(t *testing.T) {
	const reasoning = "  private replay text  "
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input []struct {
				Type    string `json:"type"`
				Role    string `json:"role"`
				CallID  string `json:"call_id"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		items := request.Input
		if len(items) == 1 && items[0].Role == "user" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(
				w,
				`data: {"type":"response.reasoning_text.delta","item_id":"rs_1","delta":"private replay text"}`+"\n\n"+
					`data: {"type":"response.output_item.added","item":{"type":"function_call","id":"fc_1",`+
					`"call_id":"call_1","name":"read_report","arguments":"{}"}}`+"\n\n"+
					`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed",`+
					`"output":[{"type":"reasoning","id":"rs_1","content":[{"type":"reasoning_text","text":"`+
					reasoning+`"}],"summary":[{"type":"summary_text","text":"not replayable"}]}]}}`+"\n\n",
			)
			return
		}
		if len(items) == 3 && items[1].Type == "function_call" && items[2].Type == "function_call_output" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(
				w,
				`{"error":{"type":"invalid_request_error","message":"reasoning_text must be passed back"}}`,
			)
			return
		}
		if len(items) != 4 || items[1].Type != "reasoning" || len(items[1].Content) != 1 ||
			items[1].Content[0].Type != "reasoning_text" || items[1].Content[0].Text != reasoning ||
			items[2].Type != "function_call" || items[2].CallID != "call_1" ||
			items[3].Type != "function_call_output" || items[3].CallID != "call_1" {
			t.Error("continuation did not replay the exact reasoning before the matching tool call and output")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(
			w,
			`data: {"type":"response.output_text.delta","delta":"Report read."}`+"\n\n"+
				`data: {"type":"response.completed","response":{"status":"completed"}}`+"\n\n",
		)
	}))
	defer server.Close()

	model := NewLanguageModel("deepseek-flash", Config{BaseURL: server.URL})
	request := llm.Request{Messages: []aikit.Message{aikit.UserMessage("Read the report")}}
	stream, err := model.Stream(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	var parts []aikit.ContentPart
	var callID string
	for event := range stream {
		if event.Error != nil {
			t.Fatal(event.Error)
		}
		if strings.Contains(event.TextDelta, "private replay text") ||
			strings.Contains(event.ReasoningSummary, "private replay text") {
			t.Fatal("private replay state leaked into display events")
		}
		if event.Type == aikit.StreamEventToolCallDelta {
			callID = event.ToolCallID
		}
		if event.Type == aikit.StreamEventFinish {
			parts, err = DeepSeekReasoningParts(event)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(parts) != 1 || parts[0].ReasoningText != reasoning || callID != "call_1" {
		t.Fatal("provider finish did not preserve exact replay text and tool call")
	}
	request.Messages = append(request.Messages,
		aikit.Message{
			Role:    aikit.RoleAssistant,
			Content: append(parts, aikit.ToolCallPart(callID, "read_report", json.RawMessage(`{}`))),
		},
		aikit.Message{
			Role:    aikit.RoleTool,
			Content: []aikit.ContentPart{aikit.ToolResultPart(callID, "read_report", "fixture report")},
		},
	)
	_, err = model.Stream(t.Context(), request)
	var apiErr *aikit.APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("default must omit replay text: %v", err)
	}

	request.ProviderOptions = map[string]any{"openai": ProviderOptions{DeepSeekReasoningReplay: true}}
	stream, err = model.Stream(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	for event := range stream {
		if event.Error != nil {
			t.Fatal(event.Error)
		}
		if event.Type == aikit.StreamEventTextDelta {
			text.WriteString(event.TextDelta)
		}
	}
	if text.String() != "Report read." {
		t.Fatalf("replayed continuation text = %q", text.String())
	}
}
