package openai

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/open-ai-sdk/ai-go/aikit"
)

// DeepSeekReasoningParts extracts replayable reasoning from a DeepSeek
// Responses finish event. The returned parts are private provider state, not
// display content; replay them only in history sent back to DeepSeek.
func DeepSeekReasoningParts(event aikit.StreamEvent) ([]aikit.ContentPart, error) {
	if event.Type != aikit.StreamEventFinish {
		return nil, nil
	}
	metadata, ok := event.ProviderMetadata["openai"].(map[string]any)
	if !ok {
		return nil, nil
	}
	raw, ok := metadata["rawResponse"].(json.RawMessage)
	if !ok || len(raw) == 0 {
		return nil, nil
	}
	var response struct {
		Output []struct {
			Type    string                   `json:"type"`
			Content []responsesReasoningPart `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, fmt.Errorf("deepseek: decode reasoning replay: %w", err)
	}
	var parts []aikit.ContentPart
	for _, item := range response.Output {
		if item.Type != "reasoning" {
			continue
		}
		for _, part := range item.Content {
			if part.Type == "reasoning_text" && part.Text != "" {
				parts = append(parts, aikit.ReasoningPart(part.Text))
			}
		}
	}
	return parts, nil
}

// Reasoning is decoded only when explicitly enabled. In particular, source IDs
// are pointers: an absent ID is not the same as an explicitly present empty ID.
type responsesReasoningPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type responsesReasoningItem struct {
	Type    string                   `json:"type"`
	ID      *string                  `json:"id"`
	Summary []responsesReasoningPart `json:"summary"`
	// Content is decoded lazily as raw JSON because some endpoints emit
	// non-object entries (such as plain strings) in reasoning item content.
	Content []json.RawMessage `json:"content"`
}

func decodeReasoningContentParts(raw []json.RawMessage) []responsesReasoningPart {
	if len(raw) == 0 {
		return nil
	}
	parts := make([]responsesReasoningPart, 0, len(raw))
	for _, entry := range raw {
		var part responsesReasoningPart
		if err := json.Unmarshal(entry, &part); err == nil {
			parts = append(parts, part)
		}
	}
	return parts
}

type responsesReasoningChunk struct {
	Item         *responsesReasoningItem `json:"item"`
	ItemID       *string                 `json:"item_id"`
	OutputIndex  *int                    `json:"output_index"`
	SummaryIndex int                     `json:"summary_index"`
	ContentIndex int                     `json:"content_index"`
	Delta        string                  `json:"delta"`
	Text         string                  `json:"text"`
	Part         *responsesReasoningPart `json:"part"`
	Response     *struct {
		Output []responsesReasoningItem `json:"output"`
	} `json:"response"`
}

type pendingReasoningPart struct {
	kind  string
	delta strings.Builder
	text  *string
}

type pendingReasoning struct {
	parts        map[int]*pendingReasoningPart
	contentParts map[int]*pendingReasoningPart
	done         bool
}

type responsesReasoningState struct {
	emitReasoningText bool
	byID              map[string]*pendingReasoning
	byIndex           map[int]*pendingReasoning
	current           *pendingReasoning
}

func newResponsesReasoningState(emitReasoningText bool) *responsesReasoningState {
	return &responsesReasoningState{
		emitReasoningText: emitReasoningText,
		byID:              make(map[string]*pendingReasoning),
		byIndex:           make(map[int]*pendingReasoning),
	}
}

func (s *responsesReasoningState) item(id *string, index *int, added bool) *pendingReasoning {
	var item *pendingReasoning
	if id != nil {
		item = s.byID[*id]
	}
	if item == nil && index != nil {
		item = s.byIndex[*index]
	}
	if item == nil && id == nil && index == nil && !added {
		item = s.current
	}
	if item == nil {
		item = &pendingReasoning{}
	}
	if id != nil {
		s.byID[*id] = item
	}
	if index != nil {
		s.byIndex[*index] = item
	}
	s.current = item
	return item
}

func (p *pendingReasoning) part(index int) *pendingReasoningPart {
	if p.parts == nil {
		p.parts = make(map[int]*pendingReasoningPart)
	}
	part := p.parts[index]
	if part == nil {
		part = &pendingReasoningPart{kind: "summary_text"}
		p.parts[index] = part
	}
	return part
}

func (p *pendingReasoning) contentPart(index int) *pendingReasoningPart {
	if p.contentParts == nil {
		p.contentParts = make(map[int]*pendingReasoningPart)
	}
	part := p.contentParts[index]
	if part == nil {
		part = &pendingReasoningPart{kind: "reasoning_text"}
		p.contentParts[index] = part
	}
	return part
}

func (s *responsesReasoningState) handlesKind(kind string) bool {
	switch kind {
	case "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done",
		"response.reasoning_summary_part.added", "response.reasoning_summary_part.done",
		"response.output_item.added", "response.output_item.done", "response.completed":
		return true
	case "response.reasoning_text.delta", "response.reasoning_text.done":
		return s.emitReasoningText
	default:
		return false
	}
}

// dispatch returns handled only for deltas, replacing the legacy delta emission
// with an otherwise identical event carrying its raw source item_id. Summary
// part completion is not item completion; only an actual completed item emits
// a terminal summary. A completed response's output can supply such an item
// when the endpoint omitted its individual output_item.done event.
func (s *responsesReasoningState) dispatch(data, kind string, ch chan<- aikit.StreamEvent) (bool, error) {
	if !s.handlesKind(kind) {
		return false, nil
	}
	var chunk responsesReasoningChunk
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return false, fmt.Errorf("openai: unmarshal reasoning chunk: %w", err)
	}
	switch kind {
	case "response.output_item.added", "response.output_item.done":
		s.dispatchOutputItem(kind, chunk, ch)
	case "response.completed":
		if chunk.Response != nil {
			for index, output := range chunk.Response.Output {
				if output.Type == "reasoning" {
					s.item(output.ID, &index, false).finish(output, s.emitReasoningText, ch)
				}
			}
		}
	default:
		return s.dispatchPart(kind, chunk, ch), nil
	}
	return false, nil
}

func (s *responsesReasoningState) dispatchOutputItem(
	kind string,
	chunk responsesReasoningChunk,
	ch chan<- aikit.StreamEvent,
) {
	if chunk.Item == nil || chunk.Item.Type != "reasoning" {
		return
	}
	item := s.item(chunk.Item.ID, chunk.OutputIndex, kind == "response.output_item.added")
	if kind == "response.output_item.done" {
		item.finish(*chunk.Item, s.emitReasoningText, ch)
		return
	}
	if item.done {
		return
	}
	for index, summary := range chunk.Item.Summary {
		part := item.part(index)
		part.kind = summary.Type
		part.delta.WriteString(summary.Text)
	}
	if s.emitReasoningText {
		for index, content := range decodeReasoningContentParts(chunk.Item.Content) {
			part := item.contentPart(index)
			part.kind = content.Type
			part.delta.WriteString(content.Text)
		}
	}
}

func (s *responsesReasoningState) dispatchPart(
	kind string,
	chunk responsesReasoningChunk,
	ch chan<- aikit.StreamEvent,
) bool {
	item := s.item(chunk.ItemID, chunk.OutputIndex, false)
	if !item.done {
		recordReasoningPart(item, kind, chunk)
	}
	if kind != "response.reasoning_summary_text.delta" && kind != "response.reasoning_text.delta" {
		return false
	}
	if chunk.Delta != "" {
		ch <- aikit.StreamEvent{
			Type: aikit.StreamEventReasoningDelta, TextDelta: chunk.Delta,
			ReasoningID: chunk.ItemID,
		}
	}
	return true
}

func recordReasoningPart(item *pendingReasoning, kind string, chunk responsesReasoningChunk) {
	switch kind {
	case "response.reasoning_text.delta":
		item.contentPart(chunk.ContentIndex).delta.WriteString(chunk.Delta)
	case "response.reasoning_text.done":
		item.contentPart(chunk.ContentIndex).text = &chunk.Text
	case "response.reasoning_summary_text.delta":
		item.part(chunk.SummaryIndex).delta.WriteString(chunk.Delta)
	case "response.reasoning_summary_text.done":
		item.part(chunk.SummaryIndex).text = &chunk.Text
	case "response.reasoning_summary_part.added", "response.reasoning_summary_part.done":
		if chunk.Part != nil {
			part := item.part(chunk.SummaryIndex)
			part.kind = chunk.Part.Type
			if kind == "response.reasoning_summary_part.done" {
				part.text = &chunk.Part.Text
			} else if part.delta.Len() == 0 {
				part.delta.WriteString(chunk.Part.Text)
			}
		}
	}
}

func collectPendingParts(parts map[int]*pendingReasoningPart, wantKind string) []string {
	indices := make([]int, 0, len(parts))
	for index := range parts {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	var out []string
	for _, index := range indices {
		part := parts[index]
		if part.kind != wantKind {
			continue
		}
		text := part.delta.String()
		if part.text != nil {
			text = *part.text
		}
		if text = strings.TrimSpace(text); text != "" {
			out = append(out, text)
		}
	}
	return out
}

func collectWireParts(parts []responsesReasoningPart, wantKind string) []string {
	var out []string
	for _, part := range parts {
		if part.Type != wantKind {
			continue
		}
		if text := strings.TrimSpace(part.Text); text != "" {
			out = append(out, text)
		}
	}
	return out
}

func (p *pendingReasoning) finish(
	item responsesReasoningItem,
	emitReasoningText bool,
	ch chan<- aikit.StreamEvent,
) {
	if p.done {
		return
	}
	p.done = true
	var summary []string
	if item.Summary != nil {
		// The final item's summary is authoritative, even when explicitly empty.
		summary = collectWireParts(item.Summary, "summary_text")
	} else {
		summary = collectPendingParts(p.parts, "summary_text")
	}
	if len(summary) == 0 && emitReasoningText {
		if contentParts := decodeReasoningContentParts(item.Content); len(contentParts) > 0 {
			summary = collectWireParts(contentParts, "reasoning_text")
		} else {
			summary = collectPendingParts(p.contentParts, "reasoning_text")
		}
	}
	ch <- aikit.StreamEvent{
		Type: aikit.StreamEventReasoningSummary, ReasoningID: item.ID,
		ReasoningSummary: strings.Join(summary, "\n\n"),
	}
	// Keep the completion marker for deduplication, not retained summary data.
	p.parts = nil
	p.contentParts = nil
}
