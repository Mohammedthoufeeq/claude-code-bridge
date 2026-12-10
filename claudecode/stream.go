package claudecode

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
)

// StreamEventType identifies the kind of streaming event.
type StreamEventType string

const (
	EventInit      StreamEventType = "system"
	EventAssistant StreamEventType = "assistant"
	EventTool      StreamEventType = "tool"
	EventResult    StreamEventType = "result"
)

// StreamEvent is one line of --output-format stream-json --verbose output.
type StreamEvent struct {
	Type    StreamEventType `json:"type"`
	Subtype string          `json:"subtype"`

	// For assistant events:
	Text string `json:"-"` // extracted from content blocks

	// For tool events:
	ToolName string `json:"-"`

	// For result events (final):
	Result *Result `json:"-"`

	// Raw holds the full JSON object for callers that need fields not
	// extracted above.
	Raw json.RawMessage `json:"-"`
}

// streamAssistantMessage is the shape of a type=assistant event.
type streamAssistantMessage struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Message struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"message"`
}

// streamToolEvent is the shape of a type=tool event.
type streamToolEvent struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype"`
	Tool    string `json:"tool"`
}

// parseStreamEvents reads newline-delimited JSON from r and sends parsed
// events to the returned channel. The channel is closed when r is exhausted
// or an unrecoverable parse error occurs. Malformed lines are skipped.
func parseStreamEvents(r io.Reader) <-chan StreamEvent {
	ch := make(chan StreamEvent, 16)
	go func() {
		defer close(ch)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 256*1024), 1024*1024) // up to 1MB per line
		for sc.Scan() {
			line := sc.Bytes()
			if len(line) == 0 {
				continue
			}
			ev, err := parseOneEvent(line)
			if err != nil {
				continue // skip malformed lines
			}
			ch <- ev
		}
	}()
	return ch
}

func parseOneEvent(line []byte) (StreamEvent, error) {
	var peek struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(line, &peek); err != nil {
		return StreamEvent{}, fmt.Errorf("unmarshal type peek: %w", err)
	}

	ev := StreamEvent{
		Type: StreamEventType(peek.Type),
		Raw:  json.RawMessage(append([]byte(nil), line...)),
	}

	switch ev.Type {
	case EventAssistant:
		var msg streamAssistantMessage
		if err := json.Unmarshal(line, &msg); err == nil {
			ev.Subtype = msg.Subtype
			for _, c := range msg.Message.Content {
				if c.Type == "text" {
					ev.Text += c.Text
				}
			}
		}
	case EventTool:
		var tool streamToolEvent
		if err := json.Unmarshal(line, &tool); err == nil {
			ev.Subtype = tool.Subtype
			ev.ToolName = tool.Tool
		}
	case EventResult:
		var cr cliResult
		if err := json.Unmarshal(line, &cr); err == nil {
			ev.Subtype = cr.Subtype
			ev.Result = cr.toResult(0) // wall duration unknown in stream mode
		}
	default:
		// system/init or unknown — just carry the raw JSON
		var sub struct {
			Subtype string `json:"subtype"`
		}
		if err := json.Unmarshal(line, &sub); err == nil {
			ev.Subtype = sub.Subtype
		}
	}
	return ev, nil
}
