package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"google.golang.org/genai"
)

// GeminiAgent runs a call's conversation on Google's Gemini API, for when
// Claude credits aren't available. Same tools, same write gate.
type GeminiAgent struct {
	book
	client  *genai.Client
	model   string
	history []*genai.Content
}

func newGeminiAgent(client *genai.Client, model string, ledger Ledger, shop Shop) *GeminiAgent {
	return &GeminiAgent{book: book{ledger: ledger, shop: shop}, client: client, model: model}
}

func geminiTools() []*genai.Tool {
	var decls []*genai.FunctionDeclaration
	for _, t := range toolSpecs() {
		schema := map[string]any{"type": "object", "properties": t.Properties}
		if len(t.Required) > 0 {
			schema["required"] = t.Required
		}
		decls = append(decls, &genai.FunctionDeclaration{
			Name:                 t.Name,
			Description:          t.Description,
			ParametersJsonSchema: schema,
		})
	}
	return []*genai.Tool{{FunctionDeclarations: decls}}
}

func (g *GeminiAgent) Turn(ctx context.Context, text string, say func(string)) (end bool, err error) {
	g.turn++
	g.say = say
	// On a failed turn, forget it entirely so the next one starts clean.
	start := len(g.history)
	defer func() {
		if err != nil && ctx.Err() == nil {
			g.history = g.history[:start]
		}
	}()
	g.history = append(g.history, genai.NewContentFromText(text, genai.RoleUser))
	system, err := g.system(ctx)
	if err != nil {
		return false, err
	}
	cfg := &genai.GenerateContentConfig{
		SystemInstruction: &genai.Content{Parts: []*genai.Part{{Text: system}}},
		Tools:             geminiTools(),
		MaxOutputTokens:   1024,
	}

	for round := 0; round < maxToolRounds; round++ {
		// Keep every part the model sends, including thought signatures,
		// so the history we send back is exactly what it produced.
		var parts []*genai.Part
		var calls []*genai.FunctionCall
		var spoken strings.Builder
		for resp, err := range g.client.Models.GenerateContentStream(ctx, g.model, g.history, cfg) {
			if err != nil {
				if ctx.Err() != nil {
					g.history = append(g.history, genai.NewContentFromText(interruptedText(spoken.String()), genai.RoleModel))
					return false, ctx.Err()
				}
				return false, err
			}
			if len(resp.Candidates) == 0 || resp.Candidates[0].Content == nil {
				continue
			}
			for _, p := range resp.Candidates[0].Content.Parts {
				parts = addPart(parts, p)
				switch {
				case p.FunctionCall != nil:
					calls = append(calls, p.FunctionCall)
				case p.Text != "" && !p.Thought:
					spoken.WriteString(p.Text)
					say(p.Text)
				}
			}
		}
		if ctx.Err() != nil {
			g.history = append(g.history, genai.NewContentFromText(interruptedText(spoken.String()), genai.RoleModel))
			return false, ctx.Err()
		}
		if len(parts) == 0 {
			return g.end, errors.New("empty reply from Gemini")
		}
		g.history = append(g.history, &genai.Content{Role: string(genai.RoleModel), Parts: parts})
		if len(calls) == 0 {
			return g.end, nil
		}

		var results []*genai.Part
		for _, c := range calls {
			input, err := json.Marshal(c.Args)
			if err != nil {
				input = nil
			}
			out, isErr := g.runTool(context.WithoutCancel(ctx), c.Name, input)
			key := "output"
			if isErr {
				key = "error"
			}
			results = append(results, &genai.Part{FunctionResponse: &genai.FunctionResponse{
				ID: c.ID, Name: c.Name, Response: map[string]any{key: out},
			}})
		}
		g.history = append(g.history, &genai.Content{Role: string(genai.RoleUser), Parts: results})
	}
	return g.end, errors.New("too many tool rounds")
}

// geminiModels lists the models this key can use for chat, best guess first.
func geminiModels(ctx context.Context, client *genai.Client) ([]string, error) {
	var out []string
	for m, err := range client.Models.All(ctx) {
		if err != nil {
			return nil, err
		}
		if !slices.Contains(m.SupportedActions, "generateContent") {
			continue
		}
		name := strings.TrimPrefix(m.Name, "models/")
		skip := false
		for _, bad := range []string{"image", "tts", "audio", "live", "embedding", "robotics", "computer", "gemma"} {
			if strings.Contains(name, bad) {
				skip = true
			}
		}
		if !skip && strings.HasPrefix(name, "gemini") {
			out = append(out, name)
		}
	}
	// Prefer stable flash-lite (largest free quota), then flash; newest first.
	rank := func(n string) int {
		r := 0
		if strings.Contains(n, "preview") || strings.Contains(n, "exp") {
			r += 10
		}
		switch {
		case strings.Contains(n, "flash-lite"):
		case strings.Contains(n, "flash"):
			r += 1
		default:
			r += 5
		}
		return r
	}
	slices.SortStableFunc(out, func(a, b string) int {
		if d := rank(a) - rank(b); d != 0 {
			return d
		}
		return strings.Compare(b, a)
	})
	return out, nil
}

// addPart collects streamed parts into a history Gemini will accept: empty
// parts are dropped (their thought signature moves onto the previous part)
// and consecutive text chunks are joined.
func addPart(parts []*genai.Part, p *genai.Part) []*genai.Part {
	empty := p.Text == "" && p.FunctionCall == nil && p.FunctionResponse == nil && p.InlineData == nil &&
		p.FileData == nil && p.ExecutableCode == nil && p.CodeExecutionResult == nil
	var last *genai.Part
	if n := len(parts); n > 0 {
		last = parts[n-1]
	}
	if empty {
		if len(p.ThoughtSignature) > 0 && last != nil && len(last.ThoughtSignature) == 0 {
			last.ThoughtSignature = p.ThoughtSignature
		}
		return parts
	}
	if p.Text != "" && p.FunctionCall == nil && last != nil && last.Text != "" && last.FunctionCall == nil &&
		last.Thought == p.Thought && len(p.ThoughtSignature) == 0 {
		last.Text += p.Text
		return parts
	}
	cp := *p
	return append(parts, &cp)
}
