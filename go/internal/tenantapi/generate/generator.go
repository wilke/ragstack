package generate

import (
	"context"
	"strconv"
	"strings"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// SystemPrompt is llm._SYSTEM_PROMPT, the untemplated answer's system
// message.
const SystemPrompt = "You are a helpful assistant. Answer the question using ONLY the provided " +
	"context passages. If the context does not contain the answer, say you don't " +
	"know rather than inventing one. Cite the passages you used as [n]."

// NoPassages is format_context's text for an empty source list.
const NoPassages = "(no relevant passages found)"

// Generator is llm.RagGenerator: an answer from a question and its sources.
type Generator struct {
	llm             *Client
	maxContextChars int
}

// NewGenerator wraps a client; maxContextChars is LLM_MAX_CONTEXT_CHARS.
func NewGenerator(c *Client, maxContextChars int) *Generator {
	return &Generator{llm: c, maxContextChars: maxContextChars}
}

// Model is the model the generator asks for (the response's `model` echo).
func (g *Generator) Model() string { return g.llm.Model() }

// Client is the chat client (the rewriters share it).
func (g *Generator) Client() *Client { return g.llm }

// Generate is RagGenerator.generate: the default prompt, maxTokens
// (LLM_MAX_OUTPUT_TOKENS).
func (g *Generator) Generate(ctx context.Context, query string, sources []wire.Source, maxTokens int) (string, error) {
	user := "Context:\n" + g.FormatContext(sources) + "\n\nQuestion: " + query
	text, _, err := g.llm.CompleteDetailed(ctx, []Message{{"system", SystemPrompt}, {"user", user}}, maxTokens)
	return text, err
}

// GenerateWith is RagGenerator.generate_with: an already rendered pair of
// messages; truncated is finish_reason == "length".
func (g *Generator) GenerateWith(ctx context.Context, system, user string, maxTokens int) (string, bool, error) {
	text, reason, err := g.llm.CompleteDetailed(ctx, []Message{{"system", system}, {"user", user}}, maxTokens)
	if err != nil {
		return "", false, err
	}
	return text, reason == "length", nil
}

// FormatContext is RagGenerator.format_context.
func (g *Generator) FormatContext(sources []wire.Source) string {
	if len(sources) == 0 {
		return NoPassages
	}
	return formatContext(sources, g.maxContextChars)
}

const (
	ctxBefore   = "(context before)\n"
	ctxPassage  = "(passage)\n"
	ctxAfter    = "(context after)\n"
	ctxEllipsis = "…"
)

// passageText is RagGenerator._passage_text; ok=false is Python's None
// (the passage alone does not fit room).
func passageText(s wire.Source, room int) (string, bool) {
	if len(s.Context) == 0 {
		return s.Content, true
	}
	passage := ctxPassage + s.Content
	spare := room - runeLen(passage)
	if spare < 0 {
		return "", false
	}
	var bs, as []string
	for _, c := range s.Context {
		if c.Position < 0 {
			bs = append(bs, c.Content)
		} else if c.Position > 0 {
			as = append(as, c.Content)
		}
	}
	before, after := strings.Join(bs, "\n"), strings.Join(as, "\n")
	wantB, wantA := 0, 0
	if before != "" {
		wantB = runeLen(ctxBefore) + runeLen(before) + 1
	}
	if after != "" {
		wantA = 1 + runeLen(ctxAfter) + runeLen(after)
	}
	var giveB, giveA int
	if wantB+wantA <= spare {
		giveB, giveA = wantB, wantA
	} else {
		giveB = min(wantB, floorDiv(spare, 2))
		giveA = min(wantA, spare-giveB)
		giveB = min(wantB, spare-giveA)
	}
	var parts []string
	headB := runeLen(ctxBefore) + 1 + runeLen(ctxEllipsis)
	if giveB == wantB && before != "" {
		parts = append(parts, ctxBefore+before)
	} else if giveB > headB {
		parts = append(parts, ctxBefore+ctxEllipsis+pySuffix(before, giveB-headB))
	}
	parts = append(parts, passage)
	headA := 1 + runeLen(ctxAfter) + runeLen(ctxEllipsis)
	if giveA == wantA && after != "" {
		parts = append(parts, ctxAfter+after)
	} else if giveA > headA {
		parts = append(parts, ctxAfter+pyPrefix(after, giveA-headA)+ctxEllipsis)
	}
	return strings.Join(parts, "\n"), true
}

// formatContext is RagGenerator._format_context.
func formatContext(sources []wire.Source, maxContextChars int) string {
	n := len(sources)
	window := 0
	for _, s := range sources {
		for _, c := range s.Context {
			p := c.Position
			if p < 0 {
				p = -p
			}
			window = max(window, p)
		}
	}
	budget := maxContextChars * (2*window + 1)
	share := budget
	if n > 0 {
		share = floorDiv(budget, n)
	}
	var parts []string
	used := 0
	for i := 1; i <= n; i++ {
		s := sources[i-1]
		prefix := "[" + strconv.Itoa(i) + "] "
		sep := 0
		if len(parts) > 0 {
			sep = 2
		}
		left := budget - used - sep - runeLen(prefix)
		room := max(left-(n-i)*share, min(left, share))
		text, ok := passageText(s, room)
		if !ok {
			text, ok = passageText(s, left)
		}
		if !ok {
			text = s.Content
		}
		block := prefix + text
		if len(parts) > 0 && used+sep+runeLen(block) > budget {
			break
		}
		if len(parts) == 0 && runeLen(block) > budget {
			block = pyPrefix(block, budget)
		}
		parts = append(parts, block)
		used += sep + runeLen(block)
	}
	return strings.Join(parts, "\n\n")
}

// FallbackAnswer is query._fallback_answer: the answer of a request whose
// generation did not run or failed, naming what was retrieved.
func FallbackAnswer(prefix, query string, sources []wire.Source) string {
	if len(sources) > 0 {
		return prefix + " retrieved " + strconv.Itoa(len(sources)) + " chunks for query " + pyRepr(query) +
			"; top score " + strconv.FormatFloat(sources[0].Score, 'f', 4, 64)
	}
	return prefix + " no relevant chunks found for query " + pyRepr(query)
}

// Fallback answer prefixes (query.py).
const (
	PrefixNotConfigured = "[LLM not configured]"
	PrefixFailed        = "[answer generation failed]"
)
