package api

import (
	"fmt"
	"strings"

	"github.com/ai-novel/studio/ent"
)

func renderOutlinePhaseRows(rows []*ent.OutlinePhase) string {
	var builder strings.Builder
	for index, row := range rows {
		if index > 0 {
			builder.WriteString("\n\n")
		}
		fmt.Fprintf(&builder, "阶段%d｜%s\n", row.Ordinal, strings.TrimSpace(row.Title))
		if row.ChapterStart > 0 && row.ChapterEnd >= row.ChapterStart {
			fmt.Fprintf(&builder, "参考章节：%d-%d\n", row.ChapterStart, row.ChapterEnd)
		}
		fmt.Fprintf(&builder, "阶段目标：%s\n事件链：\n", strings.TrimSpace(row.Goal))
		for eventIndex, event := range row.Events {
			fmt.Fprintf(&builder, "%d. %s\n", eventIndex+1, strings.TrimSpace(event))
		}
		fmt.Fprintf(&builder, "因果牵引：%s\n阶段终点：%s", strings.TrimSpace(row.CausalHook), strings.TrimSpace(row.EndState))
	}
	return builder.String()
}
