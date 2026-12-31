package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// stepStreamParser extracts complete `{...}` step objects incrementally from
// a streamed JSON tool-call input like `{"steps":[{...},{...}]}` as deltas arrive.
type stepStreamParser struct {
	buf      strings.Builder
	scanPos  int
	inSteps  bool
	done     bool
	inStr    bool
	esc      bool
	depth    int
	objStart int
}

func (p *stepStreamParser) feed(delta string) []json.RawMessage {
	if p.done || delta == "" {
		return nil
	}
	p.buf.WriteString(delta)
	s := p.buf.String()
	var out []json.RawMessage

	if !p.inSteps {
		idx := strings.Index(s[p.scanPos:], `"steps"`)
		if idx < 0 {
			if len(s) > 12 {
				p.scanPos = len(s) - 12
			}
			return nil
		}
		after := p.scanPos + idx + len(`"steps"`)
		br := strings.IndexByte(s[after:], '[')
		if br < 0 {
			return nil
		}
		p.inSteps = true
		p.scanPos = after + br + 1
		p.objStart = -1
	}

	for i := p.scanPos; i < len(s); i++ {
		c := s[i]
		if p.inStr {
			if p.esc {
				p.esc = false
			} else if c == '\\' {
				p.esc = true
			} else if c == '"' {
				p.inStr = false
			}
			continue
		}
		switch c {
		case '"':
			p.inStr = true
		case '{':
			if p.depth == 0 {
				p.objStart = i
			}
			p.depth++
		case '}':
			if p.depth > 0 {
				p.depth--
				if p.depth == 0 && p.objStart >= 0 {
					out = append(out, json.RawMessage(append([]byte(nil), s[p.objStart:i+1]...)))
					p.objStart = -1
				}
			}
		case ']':
			if p.depth == 0 {
				p.done = true
				p.scanPos = i + 1
				return out
			}
		}
	}
	p.scanPos = len(s)
	return out
}

type streamResult struct {
	ToolID          string
	ToolName        string
	ToolArgs        string
	Text            string
	ThinkingBlocks  []map[string]any
	AssistantBlocks []map[string]any
	CacheReadTokens int
	Streamed        bool
}

type httpStatusError struct {
	Status int
	Body   string
}

func (e *httpStatusError) Error() string {
	b := e.Body
	if len(b) > 400 {
		b = b[:400]
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, b)
}

func doWithRetry(ctx context.Context, client *http.Client, makeReq func() (*http.Request, error)) (*http.Response, error) {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		req, err := makeReq()
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			if attempt < 2 {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(time.Duration(500<<attempt) * time.Millisecond):
				}
				continue
			}
			return nil, lastErr
		}
		if (resp.StatusCode == 429 || resp.StatusCode == 503 || resp.StatusCode == 529) && attempt < 2 {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(600<<attempt) * time.Millisecond):
			}
			continue
		}
		if resp.StatusCode >= 400 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			return nil, &httpStatusError{Status: resp.StatusCode, Body: strings.TrimSpace(string(b))}
		}
		return resp, nil
	}
	return nil, lastErr
}

func postLLM(ctx context.Context, client *http.Client, prov flowProvider, body map[string]any, stream bool) (*http.Response, error) {
	payload := make(map[string]any, len(body)+1)
	for k, v := range body {
		payload[k] = v
	}
	if stream {
		payload["stream"] = true
	}
	rawBody, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return doWithRetry(ctx, client, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, "POST", prov.URL, bytes.NewReader(rawBody))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if prov.Kind == "anthropic" {
			req.Header.Set("anthropic-version", "2023-06-01")
			if prov.APIKey != "" {
				req.Header.Set("x-api-key", prov.APIKey)
			}
		} else if prov.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+prov.APIKey)
		}
		return req, nil
	})
}

type anthropicSSEEvent struct {
	Type    string `json:"type"`
	Message *struct {
		Usage *struct {
			CacheReadInputTokens int `json:"cache_read_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
		Data string `json:"data"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		PartialJSON string `json:"partial_json"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
	} `json:"delta"`
}

func streamAnthropic(ctx context.Context, client *http.Client, prov flowProvider, body map[string]any, stream bool, onStep func(json.RawMessage) error) (streamResult, error) {
	resp, err := postLLM(ctx, client, prov, body, stream)
	if err != nil {
		return streamResult{}, err
	}
	defer resp.Body.Close()

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !stream || strings.Contains(ct, "application/json") {
		return parseAnthropicJSON(resp.Body, onStep)
	}

	var res streamResult
	res.Streamed = true
	var parser stepStreamParser
	var toolArgs strings.Builder
	var textBuf strings.Builder
	var curType string
	var curThinking strings.Builder
	var curSig strings.Builder
	var curRedacted string

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<16), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var ev anthropicSSEEvent
		if json.NewDecoder(strings.NewReader(data)).Decode(&ev) != nil {
			continue
		}
		switch ev.Type {
		case "message_start":
			if ev.Message != nil && ev.Message.Usage != nil {
				res.CacheReadTokens = ev.Message.Usage.CacheReadInputTokens
			}
		case "content_block_start":
			if cb := ev.ContentBlock; cb != nil {
				curType = cb.Type
				switch curType {
				case "tool_use":
					res.ToolID = cb.ID
					res.ToolName = cb.Name
					toolArgs.Reset()
				case "thinking":
					curThinking.Reset()
					curSig.Reset()
				case "redacted_thinking":
					curRedacted = cb.Data
				}
			}
		case "content_block_delta":
			if d := ev.Delta; d != nil {
				switch d.Type {
				case "input_json_delta":
					toolArgs.WriteString(d.PartialJSON)
					if onStep != nil && res.ToolName == "iphone" {
						for _, st := range parser.feed(d.PartialJSON) {
							if err := onStep(st); err != nil {
								res.ToolArgs = toolArgs.String()
								res.Text = textBuf.String()
								return res, err
							}
						}
					}
				case "text_delta":
					textBuf.WriteString(d.Text)
				case "thinking_delta":
					curThinking.WriteString(d.Thinking)
				case "signature_delta":
					curSig.WriteString(d.Signature)
				}
			}
		case "content_block_stop":
			switch curType {
			case "thinking":
				blk := map[string]any{"type": "thinking", "thinking": curThinking.String()}
				if curSig.Len() > 0 {
					blk["signature"] = curSig.String()
				}
				res.ThinkingBlocks = append(res.ThinkingBlocks, blk)
			case "redacted_thinking":
				res.ThinkingBlocks = append(res.ThinkingBlocks, map[string]any{"type": "redacted_thinking", "data": curRedacted})
			}
			curType = ""
		case "error":
			return res, fmt.Errorf("anthropic stream error: %s", data)
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return res, err
	}
	res.ToolArgs = toolArgs.String()
	res.Text = textBuf.String()
	res.AssistantBlocks = buildAnthropicAssistantBlocks(res)
	return res, nil
}

func parseAnthropicJSON(r io.Reader, onStep func(json.RawMessage) error) (streamResult, error) {
	var msg struct {
		Content []map[string]any `json:"content"`
		Usage   map[string]any   `json:"usage"`
	}
	if err := json.NewDecoder(r).Decode(&msg); err != nil {
		return streamResult{}, err
	}
	var res streamResult
	res.CacheReadTokens = intFromAny(msg.Usage["cache_read_input_tokens"])
	res.AssistantBlocks = msg.Content
	for _, blk := range msg.Content {
		switch blk["type"] {
		case "tool_use":
			res.ToolID, _ = blk["id"].(string)
			res.ToolName, _ = blk["name"].(string)
			b, _ := json.Marshal(blk["input"])
			res.ToolArgs = string(b)
		case "text":
			t, _ := blk["text"].(string)
			res.Text += t
		}
	}
	if onStep != nil && res.ToolName == "iphone" && res.ToolArgs != "" {
		var p stepStreamParser
		for _, st := range p.feed(res.ToolArgs) {
			if err := onStep(st); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

func buildAnthropicAssistantBlocks(res streamResult) []map[string]any {
	var blocks []map[string]any
	blocks = append(blocks, res.ThinkingBlocks...)
	if strings.TrimSpace(res.Text) != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": res.Text})
	}
	if res.ToolID != "" && res.ToolName != "" {
		var input any = map[string]any{}
		if res.ToolArgs != "" {
			_ = json.Unmarshal([]byte(res.ToolArgs), &input)
		}
		blocks = append(blocks, map[string]any{
			"type":  "tool_use",
			"id":    res.ToolID,
			"name":  res.ToolName,
			"input": input,
		})
	}
	return blocks
}

type openAIToolCall struct {
	ID       string `json:"id"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type openAIMsg struct {
	Content   string           `json:"content"`
	ToolCalls []openAIToolCall `json:"tool_calls"`
}

func streamOpenAI(ctx context.Context, client *http.Client, prov flowProvider, body map[string]any, stream bool, onStep func(json.RawMessage) error) (streamResult, error) {
	resp, err := postLLM(ctx, client, prov, body, stream)
	if err != nil {
		return streamResult{}, err
	}
	defer resp.Body.Close()

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if !stream || strings.Contains(ct, "application/json") {
		return parseOpenAIJSON(resp.Body, onStep)
	}

	var res streamResult
	res.Streamed = true
	var parser stepStreamParser
	var toolArgs strings.Builder
	var textBuf strings.Builder

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<16), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta openAIMsg `json:"delta"`
			} `json:"choices"`
		}
		if json.NewDecoder(strings.NewReader(data)).Decode(&chunk) != nil {
			continue
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		d := chunk.Choices[0].Delta
		if d.Content != "" {
			textBuf.WriteString(d.Content)
		}
		if len(d.ToolCalls) > 0 {
			tc := d.ToolCalls[0]
			if tc.ID != "" {
				res.ToolID = tc.ID
			}
			if tc.Function.Name != "" {
				res.ToolName = tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				toolArgs.WriteString(tc.Function.Arguments)
					if onStep != nil && (res.ToolName == "" || res.ToolName == "iphone") {
						for _, st := range parser.feed(tc.Function.Arguments) {
							if err := onStep(st); err != nil {
								res.ToolArgs = toolArgs.String()
								res.Text = textBuf.String()
								return res, err
							}
						}
					}
			}
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return res, err
	}
	res.ToolArgs = toolArgs.String()
	res.Text = textBuf.String()
	return res, nil
}

func parseOpenAIJSON(r io.Reader, onStep func(json.RawMessage) error) (streamResult, error) {
	var out struct {
		Choices []struct {
			Message openAIMsg `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(r).Decode(&out); err != nil {
		return streamResult{}, err
	}
	var res streamResult
	if len(out.Choices) > 0 {
		m := out.Choices[0].Message
		res.Text = m.Content
		if len(m.ToolCalls) > 0 {
			res.ToolID = m.ToolCalls[0].ID
			res.ToolName = m.ToolCalls[0].Function.Name
			res.ToolArgs = m.ToolCalls[0].Function.Arguments
		}
	}
	if onStep != nil && res.ToolName == "iphone" && res.ToolArgs != "" {
		var p stepStreamParser
		for _, st := range p.feed(res.ToolArgs) {
			if err := onStep(st); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

func intFromAny(v any) int {
	switch x := v.(type) {
	case float64:
		return int(x)
	case int:
		return x
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	}
	return 0
}
