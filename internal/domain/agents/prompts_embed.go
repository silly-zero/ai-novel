package agents

import (
	_ "embed"
	"strings"
)

// 静态 System Prompt 统一存放在 prompts/*.tmpl 中，通过 go:embed 载入。
// 这样调整提示词无需改动 Go 代码，也便于做版本对比；文本保持与迁移前逐字一致。

//go:embed prompts/writer_base.tmpl
var writerBasePrompt string

//go:embed prompts/writer_event_batch.tmpl
var writerEventBatchPrompt string

//go:embed prompts/plot_base.tmpl
var plotBasePrompt string

//go:embed prompts/plot_event_batch.tmpl
var plotEventBatchPrompt string

//go:embed prompts/director_base.tmpl
var directorBasePrompt string

//go:embed prompts/director_event_batch.tmpl
var directorEventBatchPrompt string

//go:embed prompts/continuity_extractor.tmpl
var continuityExtractorPrompt string

//go:embed prompts/memory_extractor.tmpl
var memoryExtractorPrompt string

//go:embed prompts/world_extract.tmpl
var worldExtractPrompt string

//go:embed prompts/librarian_plan.tmpl
var librarianPlanPrompt string

//go:embed prompts/character_extract.tmpl
var characterExtractPrompt string

//go:embed prompts/reviewer_base.tmpl
var reviewerBasePrompt string

//go:embed prompts/reviewer_event_batch.tmpl
var reviewerEventBatchPrompt string

//go:embed prompts/architect_outline.tmpl
var architectOutlinePrompt string

//go:embed prompts/architect_repair.tmpl
var architectRepairPrompt string

//go:embed prompts/outline_plan.tmpl
var outlinePlanBasePrompt string

//go:embed prompts/outline_replan.tmpl
var outlineReplanBasePrompt string

// promptText 返回嵌入的模板文本，去掉文件末尾可能存在的单个换行。
func promptText(value string) string {
	return strings.TrimSuffix(value, "\n")
}
