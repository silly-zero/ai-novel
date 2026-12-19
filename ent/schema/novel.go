package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
)

// Novel holds the schema definition for the Novel entity.
type Novel struct {
	ent.Schema
}

// Fields of the Novel.
func (Novel) Fields() []ent.Field {
	return []ent.Field{
		field.String("title"),
		field.Text("description").Optional(),
		field.Text("idea").Optional(),
		field.Text("outline").Optional(),
		// style_prompt 是小说级文风/人称设定，生成时自动拼进作者指令，避免每章重复填写。
		field.Text("style_prompt").Optional(),
		// 累计 token 用量：每次生成/改写终态后累加，用于展示成本。
		field.Int("total_prompt_tokens").Default(0),
		field.Int("total_completion_tokens").Default(0),
		field.Int("total_tokens").Default(0),
		field.String("status").Default("Draft"),
		field.JSON("tags", []string{}).Optional(),
		field.Time("created_at").Default(time.Now),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
	}
}

// Edges of the Novel.
func (Novel) Edges() []ent.Edge {
	return []ent.Edge{
		edge.To("chapters", Chapter.Type),
		edge.To("outline_phases", OutlinePhase.Type),
	}
}
