package app

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/generate"
	"github.com/ragstack/ragstack/internal/tenantapi/httpapi"
	"github.com/ragstack/ragstack/internal/tenantapi/modelreg"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// The generation stack (plan step P18): what POST /v1/query, GET
// /v1/prompt-templates and GET /v1/models/available need beyond the read
// stack. Building it reads PROMPT_TEMPLATES_FILE and MODELS_REGISTRY_FILE and
// sends nothing.
//
// # What refuses to start
//
//   - a PROMPT_TEMPLATES_FILE Python would refuse at boot (it names a file
//     that does not exist, holds a template that does not validate, ...),
//     and one in YAML, which this build cannot read (generate/templates.go);
//   - an LLM_ENDPOINT that is not an absolute http(s) URL without userinfo,
//     query or fragment.
//
// An unreadable model registry file does not stop the server (Python starts
// with an empty registry); see modelreg.

type generation struct {
	models    *modelreg.Reader
	gens      *generate.Generators
	templates *generate.TemplateSet
	maxTokens int
	log       *slog.Logger
}

// buildGeneration wires the generation stack.
func buildGeneration(c Config, log *slog.Logger) (*generation, error) {
	s := c.Settings
	templates, err := generate.LoadTemplates(s.PromptTemplatesFile, log)
	if err != nil {
		return nil, fmt.Errorf("prompt templates: %w", err)
	}
	models := modelreg.Open(modelreg.Config{Path: s.ModelsRegistryFile, Gate: s.ModelURLAllowed, Logger: log})
	gens, err := generate.NewGenerators(generate.GeneratorsConfig{Settings: s, Models: models,
		Transport: c.LLMTransport, Logger: log})
	if err != nil {
		return nil, err
	}
	return &generation{models: models, gens: gens, templates: templates,
		maxTokens: maxOutputTokens(s), log: log}, nil
}

func maxOutputTokens(s *settings.Settings) int {
	if n := s.LLMMaxOutputTokens.Reveal(); n > 0 {
		return n
	}
	return generate.DefaultMaxTokens
}

// Expand implements httpapi.QueryExpander with the server's rewriters.
func (g *generation) Expand(ctx context.Context, query string, strategies []string) ([]string, []wire.DegradedEntry, error) {
	_, rws := g.gens.Current()
	return generate.Expand(ctx, query, strategies, rws, g.log)
}

// options are the generation routes' dependencies.
func (g *generation) options() httpapi.QueryOptions {
	return httpapi.QueryOptions{Generators: g.gens, Templates: g.templates, Models: g.models,
		MaxOutputTokens: g.maxTokens}
}
