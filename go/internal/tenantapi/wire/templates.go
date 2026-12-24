package wire

// Template outputs.
const (
	OutputText  = "text"
	OutputTable = "table"
)

// TemplateSlot declares one template_vars key. Label is omitted when unset.
type TemplateSlot struct {
	Name     string  `json:"name"`
	Required bool    `json:"required"`
	MaxLen   int     `json:"max_len"`
	Label    *string `json:"label,omitempty"`
}

// PromptTemplate is one declaration (never the system/user bodies). Columns is
// present exactly for output "table"; MaxOutputTokens is omitted when unset.
type PromptTemplate struct {
	ID              string         `json:"id"`
	Version         int            `json:"version"`
	Hash            string         `json:"hash"`
	Label           string         `json:"label"`
	Output          string         `json:"output"`
	Columns         []string       `json:"columns,omitempty"`
	MaxOutputTokens *int           `json:"max_output_tokens,omitempty"`
	Slots           []TemplateSlot `json:"slots"`
}

func (t PromptTemplate) MarshalJSON() ([]byte, error) {
	type plain PromptTemplate
	if t.Slots == nil {
		t.Slots = []TemplateSlot{}
	}
	return Marshal(plain(t))
}

// PromptTemplatesResponse is GET /v1/prompt-templates, ordered by id.
type PromptTemplatesResponse struct {
	Templates []PromptTemplate `json:"templates"`
}

func (r PromptTemplatesResponse) MarshalJSON() ([]byte, error) {
	type plain PromptTemplatesResponse
	if r.Templates == nil {
		r.Templates = []PromptTemplate{}
	}
	return Marshal(plain(r))
}

// Hot-swappable model tasks.
const (
	TaskLLM      = "llm"
	TaskReranker = "reranker"
)

// AvailableModel is one entry of GET /v1/models/available.
type AvailableModel struct {
	ID       string `json:"id"`
	Task     string `json:"task"`
	Label    string `json:"label"`
	Model    string `json:"model"`
	Provider string `json:"provider"`
}

// AvailableModelsResponse is GET /v1/models/available.
type AvailableModelsResponse struct {
	Models []AvailableModel `json:"models"`
}

func (r AvailableModelsResponse) MarshalJSON() ([]byte, error) {
	type plain AvailableModelsResponse
	if r.Models == nil {
		r.Models = []AvailableModel{}
	}
	return Marshal(plain(r))
}
