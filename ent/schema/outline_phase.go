package schema

import (
	"fmt"
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// OutlinePhase stores one independently editable story phase.
type OutlinePhase struct {
	ent.Schema
}

func (OutlinePhase) Fields() []ent.Field {
	return []ent.Field{
		field.String("phase_key").NotEmpty(),
		field.Int("ordinal").Positive(),
		field.String("title").NotEmpty(),
		field.Text("goal").NotEmpty(),
		field.JSON("events", []string{}).Optional(),
		field.Text("causal_hook").NotEmpty(),
		field.Text("end_state").NotEmpty(),
		field.String("status").Default("planned").Validate(func(value string) error {
			switch value {
			case "planned", "in_progress", "frozen":
				return nil
			default:
				return fmt.Errorf("invalid outline phase status")
			}
		}),
		field.Int("chapter_start").Optional(),
		field.Int("chapter_end").Optional(),
		field.Int("version").Default(1).Positive(),
		field.Time("created_at").Default(time.Now),
		field.Time("updated_at").Default(time.Now).UpdateDefault(time.Now),
	}
}

func (OutlinePhase) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("novel", Novel.Type).
			Ref("outline_phases").
			Unique().
			Required(),
	}
}

func (OutlinePhase) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("phase_key").Edges("novel").Unique(),
		index.Fields("ordinal").Edges("novel").Unique(),
	}
}
