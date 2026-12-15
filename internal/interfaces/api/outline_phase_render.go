package api

import (
	"context"
	"fmt"
	"strings"

	"github.com/ai-novel/studio/ent"
	"github.com/ai-novel/studio/ent/novel"
	"github.com/ai-novel/studio/ent/outlinephase"
)

// syncNovelOutlineFromPhases 在调用方事务内把全部阶段渲染回 novel.outline。
// 章节生成与预览读取的是 novel.outline，阶段编辑后必须同步，否则修改不会进入生成上下文。
func syncNovelOutlineFromPhases(ctx context.Context, client *ent.Client, novelID int) (string, error) {
	rows, err := client.OutlinePhase.Query().
		Where(outlinephase.HasNovelWith(novel.ID(novelID))).
		Order(outlinephase.ByOrdinal()).
		All(ctx)
	if err != nil {
		return "", fmt.Errorf("load outline phases for sync: %w", err)
	}
	rendered := renderOutlinePhaseRows(rows)
	if _, err := client.Novel.UpdateOneID(novelID).SetOutline(rendered).Save(ctx); err != nil {
		return "", fmt.Errorf("sync novel outline from phases: %w", err)
	}
	return rendered, nil
}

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
