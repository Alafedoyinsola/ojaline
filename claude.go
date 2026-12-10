package main

import (
	"context"
	"errors"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// Agent runs a call's conversation on Claude.
type Agent struct {
	book
	client   anthropic.Client
	model    anthropic.Model
	messages []anthropic.MessageParam
}

func newAgent(client anthropic.Client, model string, ledger Ledger, shop Shop) *Agent {
	return &Agent{book: book{ledger: ledger, shop: shop}, client: client, model: anthropic.Model(model)}
}

func claudeTools() []anthropic.ToolUnionParam {
	var out []anthropic.ToolUnionParam
	for _, t := range toolSpecs() {
		out = append(out, anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{
			Name:                t.Name,
			Description:         anthropic.String(t.Description),
			InputSchema:         anthropic.ToolInputSchemaParam{Properties: t.Properties, Required: t.Required},
			EagerInputStreaming: anthropic.Bool(true),
		}})
	}
	return out
}

func (a *Agent) Turn(ctx context.Context, text string, say func(string)) (end bool, err error) {
	a.startTurn(say)
	start := len(a.messages)
	defer func() {
		if err != nil && ctx.Err() == nil {
			a.messages = a.messages[:start]
			if msg := a.salvage(); msg != "" {
				say(msg)
				a.messages = append(a.messages,
					anthropic.NewUserMessage(anthropic.NewTextBlock(text)),
					anthropic.NewAssistantMessage(anthropic.NewTextBlock(msg)))
				end, err = a.end, nil
			}
		}
	}()
	a.messages = append(a.messages, anthropic.NewUserMessage(anthropic.NewTextBlock(a.userText(text))))
	system, err := a.system(ctx)
	if err != nil {
		return false, err
	}

	for round := 0; round < maxToolRounds; round++ {
		stream := a.client.Messages.NewStreaming(ctx, anthropic.MessageNewParams{
			Model:        a.model,
			MaxTokens:    2048,
			System:       []anthropic.TextBlockParam{{Text: system}},
			Messages:     a.messages,
			Tools:        claudeTools(),
			OutputConfig: anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffortLow},
		})
		var msg anthropic.Message
		var spoken strings.Builder
		for stream.Next() {
			ev := stream.Current()
			if err := msg.Accumulate(ev); err != nil {
				return false, err
			}
			if d, ok := ev.AsAny().(anthropic.ContentBlockDeltaEvent); ok {
				if t, ok := d.Delta.AsAny().(anthropic.TextDelta); ok && t.Text != "" {
					spoken.WriteString(t.Text)
					say(t.Text)
				}
			}
		}
		if err := stream.Err(); err != nil {
			if ctx.Err() != nil {
				// Barged in: keep what was already said so the history
				// stays a valid user/assistant alternation.
				a.messages = append(a.messages, anthropic.NewAssistantMessage(anthropic.NewTextBlock(interruptedText(spoken.String()))))
				a.cutOff = true
				return false, ctx.Err()
			}
			return false, err
		}
		a.messages = append(a.messages, msg.ToParam())

		if msg.StopReason != anthropic.StopReasonToolUse {
			return a.end, nil
		}
		var results []anthropic.ContentBlockParamUnion
		for _, block := range msg.Content {
			tu, ok := block.AsAny().(anthropic.ToolUseBlock)
			if !ok {
				continue
			}
			// Ledger writes finish even if the caller talks over us, so the
			// book and the conversation never disagree.
			out, isErr := a.runTool(context.WithoutCancel(ctx), tu.Name, []byte(tu.JSON.Input.Raw()))
			results = append(results, anthropic.NewToolResultBlock(tu.ID, out, isErr))
		}
		a.messages = append(a.messages, anthropic.NewUserMessage(results...))
		if a.end && spoken.Len() > 0 {
			return true, nil // goodbye said and hang-up asked for
		}
	}
	return a.end, errors.New("too many tool rounds")
}

// interruptedText is what we keep of a reply the caller spoke over: just
// the words already said. The interruption itself is noted on the caller's
// next message (book.userText).
func interruptedText(spoken string) string {
	if strings.TrimSpace(spoken) == "" {
		return "..."
	}
	return spoken
}
