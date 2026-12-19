package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// GenerationRecord stores a compact history row for each finished generation /
// revision request: terminal status, error code, and token usage. It is
// best-effort diagnostics data (writing failure never blocks generation).
type GenerationRecord struct {
	ent.Schema
}

func (GenerationRecord) Fields() []ent.Field {
	return []ent.Field{
		field.String("novel_id"),
		field.String("generation_id"),
		field.String("kind").Default("chapter"), // chapter | event | revision
		field.String("status"),                  // success | error | cancelled
		field.Text("message").Optional(),
		field.String("error_code").Optional(),
		field.Int("prompt_tokens").Default(0),
		field.Int("completion_tokens").Default(0),
		field.Int("total_tokens").Default(0),
		field.Time("created_at").Default(time.Now),
	}
}

func (GenerationRecord) Edges() []ent.Edge {
	return nil
}

func (GenerationRecord) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("novel_id", "created_at"),
		index.Fields("generation_id"),
	}
}
